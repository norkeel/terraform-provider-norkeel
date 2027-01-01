package provider_test

// Tests for the norkeel_organization_members data source
// (datasource_organization_members.go, T14-1 of task-14-brief-amended.md,
// registered as NewOrganizationMembersDataSource in provider.go's
// DataSources()): flattened member attributes (invited_by staying null,
// accepted_at null until the person accepts, the address in lower case), and
// the collectAll repeated-cursor guard below.

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const membersDataSource = "data.norkeel_organization_members.m"

const membersDSHCL = `
provider "norkeel" {}
data "norkeel_organization_members" "m" {}
`

// Fails if any of id/email/role/created_at is missing from the flattened
// member, or if invited_by (never written on API-created rows) or accepted_at
// (the person has not accepted) are anything but null.
func TestOrganizationMembersDataSource_ReadAllAttributes(t *testing.T) {
	api := setupFake(t)
	id := api.SeedMember(testOrg, "member@example.com", "viewer")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config: membersDSHCL,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(membersDataSource, "members.#", "1"),
				resource.TestCheckResourceAttr(membersDataSource, "members.0.id", id),
				resource.TestCheckResourceAttr(membersDataSource, "members.0.email", "member@example.com"),
				resource.TestCheckResourceAttr(membersDataSource, "members.0.role", "viewer"),
				resource.TestCheckResourceAttrSet(membersDataSource, "members.0.created_at"),
				resource.TestCheckNoResourceAttr(membersDataSource, "members.0.invited_by"),
				resource.TestCheckNoResourceAttr(membersDataSource, "members.0.accepted_at"),
			),
		}},
	})
}

// Fails if a member who accepted has no accepted_at, if it is another time than
// the API's, if one member's acceptance shows on another, or if an address the
// API stores with capitals reaches the configuration as it is: comparing it
// with a norkeel_organization_member's email (always lower case) would fail.
func TestOrganizationMembersDataSource_AcceptedAtAndEmailInLowerCase(t *testing.T) {
	api := setupFake(t)
	const first, second = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	api.SeedMemberWithID(testOrg, first, "Anna@Example.com", "owner") // created second 1 of the fake's epoch
	api.SeedMemberWithID(testOrg, second, "bob@example.com", "viewer")
	api.AcceptMember(testOrg, first)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config: membersDSHCL,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(membersDataSource, "members.#", "2"),
				resource.TestCheckResourceAttr(membersDataSource, "members.0.id", first),
				resource.TestCheckResourceAttr(membersDataSource, "members.0.email", "anna@example.com"),
				resource.TestCheckResourceAttr(membersDataSource, "members.1.id", second),
				resource.TestCheckResourceAttr(membersDataSource, "members.1.email", "bob@example.com"),
				resource.TestCheckNoResourceAttr(membersDataSource, "members.1.accepted_at"),
				func(s *terraform.State) error {
					a := attrs(s, membersDataSource)
					created, err := time.Parse(time.RFC3339, a["members.0.created_at"])
					if err != nil {
						return err
					}
					// AcceptMember puts the acceptance an hour after the creation.
					if got, want := a["members.0.accepted_at"], created.Add(time.Hour).Format(time.RFC3339); got != want {
						return fmt.Errorf("accepted_at = %q, want %q", got, want)
					}
					return nil
				},
			),
		}},
	})
}

// T14-15 (fixed by Task 13's collectAll, carried forward at rebase - see
// task-14-tests-report.md "Fix round 1"): the members data source is a
// collectAll consumer distinct from the Harbor-page pager (compare
// TestRegistryRepositoriesDataSource_RepeatedCursorErrors). collectAll now
// tracks every cursor it has already sent and errors the moment the API
// repeats one, per ruling T14-15 (review r1 M-1) - this proves that error
// reaches the data source read as a Terraform diagnostic rather than a
// silently truncated list.
func TestOrganizationMembersDataSource_RepeatedCursorErrors(t *testing.T) {
	api := setupFake(t)
	const cursor = "11111111-1111-4111-8111-111111111111"
	api.SeedMemberWithID(testOrg, cursor, "member@example.com", "viewer")
	api.SetRepeatingMemberCursor(testOrg, cursor)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config:      membersDSHCL,
			ExpectError: loose("repeated"),
		}},
	})
}

// MB1. Fails if the data source does not walk every page of a >100-member
// organization (collectAll with limit=100, T14-1): asserts exactly 2 GET
// requests were made, the first with limit=100 and no cursor, and that all
// 150 seeded members land in state.
func TestOrganizationMembersDataSource_WalksTwoPages(t *testing.T) {
	api := setupFake(t)
	for i := 0; i < 150; i++ {
		api.SeedMember(testOrg, fmt.Sprintf("m%03d@example.com", i), "viewer")
	}
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config: membersDSHCL,
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(membersDataSource, "members.#", "150"),
				func(*terraform.State) error {
					gets := requestsMatching(api, http.MethodGet, `/members$`)
					if len(gets) != 2 {
						return fmt.Errorf("GET /members calls = %d, want exactly 2 (150 members, limit=100 per T14-1)", len(gets))
					}
					if gets[0].Query != "limit=100" {
						return fmt.Errorf("first GET query = %q, want exactly \"limit=100\" (no cursor on page 1)", gets[0].Query)
					}
					return nil
				},
			),
		}},
	})
}
