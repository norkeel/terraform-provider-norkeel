package provider_test

// Tests for what a new membership and a role change mean since a person has to
// accept a membership before it gives access: a role change must keep the row
// (one PUT, never a DELETE and a POST), a plan that would make someone an owner
// is refused before anything is written, and accepted_at may be set by the
// person at any moment, also between a plan and its apply. They share the
// helpers of resource_organization_member_test.go.

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/norkeel/terraform-provider-norkeel/internal/provider/fakeapi"
)

const ownerRefusedSummary = "Only an owner signed in to the Bridge can make someone an owner"

// memberCalls returns every request on a members path since n, in order: LIST
// for the collection's GET, the method for everything else.
func memberCalls(api *fakeapi.Server, n int) string {
	var out []string
	for _, r := range requestsSince(api, n) {
		switch {
		case !strings.Contains(r.Path, "/members"):
		case r.Method == http.MethodGet && regexp.MustCompile(membersListRE).MatchString(r.Path):
			out = append(out, "LIST")
		default:
			out = append(out, r.Method)
		}
	}
	return strings.Join(out, ",")
}

func memberID(s *terraform.State) string {
	return s.RootModule().Resources[memberResource].Primary.Attributes["id"]
}

func saveMemberID(id *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		*id = memberID(s)
		return nil
	}
}

// betweenPlanAndApply runs f after the plan was made and before it is applied.
type betweenPlanAndApply struct{ f func() }

func (b betweenPlanAndApply) CheckPlan(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse) {
	b.f()
}

// roleDrift compares the role in state with the one the refresh read, by way of
// the plan's drift: "" wants none, "viewer->admin" wants exactly that. It is how
// a step looks at the state a FAILED apply left behind, which no Check sees and
// the next refresh would hide.
type roleDrift struct{ want string }

func (d roleDrift) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	got := ""
	for _, rc := range req.Plan.ResourceDrift {
		if rc.Address != memberResource {
			continue
		}
		before, _ := rc.Change.Before.(map[string]any)
		after, _ := rc.Change.After.(map[string]any)
		if before["role"] != after["role"] {
			got = fmt.Sprintf("%v->%v", before["role"], after["role"])
		}
	}
	if got != d.want {
		resp.Error = fmt.Errorf("role in state differs from the role stored by the API as %q, want %q", got, d.want)
	}
}

func refusal(status int, code, message string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		fakeapi.WriteJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
	}
}

// ---------------------------------------------------------------- role change

// Fails if a role change removes the member (a DELETE, or a POST of a new row:
// the person would lose access until they accept again), is planned as a
// replacement, sends anything but {"role": ...}, goes to another member, lists
// the members, reads the member itself, or changes the id or created_at. The
// one GET is the refresh Terraform asks for before the plan.
func TestMemberResource_RoleChangeIsOnePutThatKeepsTheMembership(t *testing.T) {
	api := setupFake(t)
	var id, created string
	var seen int
	steps := []resource.TestStep{{
		Config: memberHCL("alice@example.com", "viewer"),
		Check: resource.ComposeTestCheckFunc(saveMemberID(&id), func(s *terraform.State) error {
			created = s.RootModule().Resources[memberResource].Primary.Attributes["created_at"]
			return nil
		}),
	}}
	for _, role := range []string{"admin", "member", "viewer"} {
		steps = append(steps, resource.TestStep{
			PreConfig: func() { seen = len(api.Requests()) },
			Config:    memberHCL("alice@example.com", role),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
				plancheck.ExpectKnownValue(memberResource, tfjsonpath.New("id"), knownvalue.StringFunc(func(v string) error {
					if v != id {
						return fmt.Errorf("planned id = %q, want %q kept", v, id)
					}
					return nil
				})),
			}},
			Check: func(s *terraform.State) error {
				if got := memberCalls(api, seen); got != "GET,PUT" {
					return fmt.Errorf("the role change did %q, want GET,PUT (the refresh, then one PUT)", got)
				}
				put := requestsSince(api, seen)[len(requestsSince(api, seen))-1]
				if want := "/organizations/" + testOrg + "/members/" + id; !strings.HasSuffix(put.Path, want) {
					return fmt.Errorf("PUT %s, want %s", put.Path, want)
				}
				if got, want := compactJSON(t, put.Body), `{"role":"`+role+`"}`; got != want {
					return fmt.Errorf("PUT body = %s, want exactly %s", got, want)
				}
				a := s.RootModule().Resources[memberResource].Primary.Attributes
				if a["id"] != id || a["created_at"] != created || a["role"] != role || a["email"] != "alice@example.com" {
					return fmt.Errorf("state = %v, want role %s on the same membership %s created %s", a, role, id, created)
				}
				if got := api.MemberRoles(testOrg); len(got) != 1 || got["alice@example.com"] != role {
					return fmt.Errorf("fake members = %v, want only alice as %s", got, role)
				}
				return nil
			},
		})
	}
	resource.UnitTest(t, resource.TestCase{IsUnitTest: true, ProtoV6ProviderFactories: factories(), Steps: steps})
}

// Fails if a role change of a member who HAS access takes it away: the id and
// accepted_at must survive in the API and in the state. The plan promises no
// accepted_at although the state has one, because the time may still change
// before the apply (TestMemberResource_ANewAcceptanceTimeBetweenThePlanAndTheApplyIsSaved).
func TestMemberResource_RoleChangeOfAnAcceptedMemberKeepsTheirAccess(t *testing.T) {
	api := setupFake(t)
	id := api.SeedMember(testOrg, "alice@example.com", "viewer")
	api.AcceptMember(testOrg, id)
	var accepted string
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				ResourceName: memberResource, ImportState: true, ImportStatePersist: true,
				Config: memberHCL("alice@example.com", "viewer"), ImportStateId: id,
				ImportStateCheck: func(is []*terraform.InstanceState) error {
					if accepted = is[0].Attributes["accepted_at"]; accepted == "" {
						return fmt.Errorf("imported accepted_at is empty for a member who accepted: %v", is[0].Attributes)
					}
					return nil
				},
			},
			{
				Config: memberHCL("alice@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue(memberResource, tfjsonpath.New("accepted_at")),
				}},
				Check: func(s *terraform.State) error {
					a := s.RootModule().Resources[memberResource].Primary.Attributes
					if a["id"] != id || a["accepted_at"] != accepted || a["role"] != "admin" {
						return fmt.Errorf("state = %v, want admin on membership %s accepted at %s", a, id, accepted)
					}
					if w := strings.Join(memberWrites(api, 0), ","); w != "PUT" {
						return fmt.Errorf("wrote %q, want one PUT", w)
					}
					return nil
				},
			},
		},
	})
}

// Fails if the plan of a role change promises that accepted_at stays null: the
// person may accept before the apply, and Terraform then ends a correct apply
// with "Provider produced inconsistent result after apply".
func TestMemberResource_AcceptingBetweenThePlanAndTheApplyOfARoleChangeIsSaved(t *testing.T) {
	api := setupFake(t)
	var id string
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				Config: memberHCL("alice@example.com", "viewer"),
				Check: resource.ComposeTestCheckFunc(saveMemberID(&id),
					resource.TestCheckNoResourceAttr(memberResource, "accepted_at")),
			},
			{
				Config: memberHCL("alice@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue(memberResource, tfjsonpath.New("accepted_at")),
					betweenPlanAndApply{func() {
						if !api.AcceptMember(testOrg, id) {
							t.Errorf("member %s missing from the fake", id)
						}
					}},
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
					resource.TestCheckResourceAttr(memberResource, "role", "admin"),
					resource.TestCheckResourceAttrSet(memberResource, "accepted_at"),
				),
			},
		},
	})
}

// Fails if the plan of a role change promises the accepted_at that the state
// has: the platform adds some owner rows itself, with a time on them, and the
// person's own acceptance replaces that time. When that happens between the plan
// and the apply, the apply must succeed and save the new time.
func TestMemberResource_ANewAcceptanceTimeBetweenThePlanAndTheApplyIsSaved(t *testing.T) {
	api := setupFake(t)
	seedOwner(t, api, "other@example.com")
	const before, after = "2026-09-20T08:00:00Z", "2026-10-01T09:30:00Z"
	id := api.SeedMember(testOrg, "boss@example.com", "owner")
	member := func(role, accepted string) map[string]any {
		return map[string]any{"id": id, "org_id": testOrg, "email": "boss@example.com", "role": role,
			"pending": false, "created_at": "2026-09-20T08:00:00Z", "accepted_at": accepted}
	}
	route := "/organizations/" + testOrg + "/members/" + id
	current := member("owner", before)
	api.Handlers["GET "+route] = func(w http.ResponseWriter, _ *http.Request) { fakeapi.WriteJSON(w, http.StatusOK, current) }
	api.Handlers["PUT "+route] = func(w http.ResponseWriter, _ *http.Request) {
		current = member("admin", after)
		fakeapi.WriteJSON(w, http.StatusOK, current)
	}
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			importOwner("boss@example.com", id),
			{
				Config: memberHCL("boss@example.com", "owner"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.TestCheckResourceAttr(memberResource, "accepted_at", before),
			},
			{
				Config: memberHCL("boss@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(memberResource, "id", id),
					resource.TestCheckResourceAttr(memberResource, "role", "admin"),
					resource.TestCheckResourceAttr(memberResource, "accepted_at", after),
				),
			},
		},
	})
}

// Fails if a person who has not accepted makes a role change fail or writes an
// accepted_at into the state, or if accepting later is not read into the state
// or plans a change by itself.
func TestMemberResource_AcceptedAtIsNullUntilThePersonAccepts(t *testing.T) {
	api := setupFake(t)
	var id string
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: memberHCL("alice@example.com", "viewer"), Check: saveMemberID(&id)},
			{
				Config: memberHCL("alice@example.com", "member"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(memberResource, "role", "member"),
					resource.TestCheckNoResourceAttr(memberResource, "accepted_at"),
				),
			},
			{
				PreConfig: func() {
					api.AcceptMember(testOrg, id)
					seen = len(api.Requests())
				},
				Config: memberHCL("alice@example.com", "member"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrSet(memberResource, "accepted_at"),
					func(*terraform.State) error {
						if w := memberWrites(api, seen); len(w) != 0 {
							return fmt.Errorf("accepting made Terraform write %v", w)
						}
						return nil
					},
				),
			},
		},
	})
}

// Fails if a person who declines between the plan and the apply of a role
// change is added again by that apply, or if the next plan does not say that
// it adds them.
func TestMemberResource_DecliningBetweenThePlanAndTheApplyOfARoleChangeIsAnError(t *testing.T) {
	api := setupFake(t)
	var id string
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: memberHCL("alice@example.com", "viewer"), Check: saveMemberID(&id)},
			{
				PreConfig: func() { seen = len(api.Requests()) },
				Config:    memberHCL("alice@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					betweenPlanAndApply{func() { api.RemoveMember(testOrg, id) }},
				}},
				ExpectError: loose("Member not found"),
			},
			{
				PreConfig: func() {
					if w := strings.Join(memberWrites(api, seen), ","); w != "PUT" {
						t.Errorf("wrote %q for a member who declined, want the one PUT the API answered with 404", w)
					}
					if got := api.MemberRoles(testOrg); len(got) != 0 {
						t.Errorf("fake members = %v, want none", got)
					}
				},
				Config: memberHCL("alice@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionCreate),
				}},
			},
		},
	})
}

// Fails if any refusal or failure of the PUT is swallowed, is reported without
// the API's message, saves the new role in the state, or makes the provider try
// a DELETE and a POST instead. 403 token_not_permitted is what a platform
// answers that does not let tokens change roles yet.
func TestMemberResource_AFailedRoleChangeKeepsTheOldRoleAndNeverFallsBack(t *testing.T) {
	for name, c := range map[string]struct {
		put     http.HandlerFunc
		want    *regexp.Regexp
		retried bool // the client sends the same PUT again after a 5xx
	}{
		"403 token_not_permitted": {
			refusal(http.StatusForbidden, "token_not_permitted", "API tokens may not modify member roles — use an owner or admin login"),
			summaryThenDetail("API tokens cannot perform this operation", "API tokens may not modify member roles"), false,
		},
		"403 insufficient_role": {
			refusal(http.StatusForbidden, "insufficient_role", "Your role in this organization does not permit this action"),
			summaryThenDetail("The API token's organization role does not allow this operation", "Your role in this organization does not permit this action"), false,
		},
		"409 last_owner": {
			refusal(http.StatusConflict, "last_owner", "The organization's last owner cannot be demoted"),
			summaryThenDetail("Cannot remove or demote the organization's last owner", "The organization's last owner cannot be demoted",
				"An owner signed in to the Bridge makes another member an owner; then apply again."), false,
		},
		"404": {
			refusal(http.StatusNotFound, "not_found", "Member not found"),
			loose("Member not found"), false,
		},
		"500": {
			refusal(http.StatusInternalServerError, "internal_error", "role change exploded"),
			loose("role change exploded"), true,
		},
		"204 without a body": {
			func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
			loose("204"), false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := setupFake(t)
			var id, route string
			var seen int
			resource.UnitTest(t, resource.TestCase{
				IsUnitTest:               true,
				ProtoV6ProviderFactories: factories(),
				Steps: []resource.TestStep{
					{Config: memberHCL("alice@example.com", "viewer"), Check: saveMemberID(&id)},
					{
						PreConfig: func() {
							route = "PUT /organizations/" + testOrg + "/members/" + id
							api.Handlers[route] = c.put
							seen = len(api.Requests())
						},
						Config:      memberHCL("alice@example.com", "admin"),
						ExpectError: c.want,
					},
					{
						PreConfig: func() {
							delete(api.Handlers, route)
							got := memberCalls(api, seen)
							if c.retried {
								got = regexp.MustCompile(`(,PUT)+$`).ReplaceAllString(got, ",PUT")
							}
							if got != "GET,PUT" {
								t.Errorf("the refused role change did %q, want GET,PUT and nothing after the refusal", got)
							}
						},
						// The state still says viewer, as the API does, and the
						// same change is planned in place again.
						Config: memberHCL("alice@example.com", "admin"),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							roleDrift{""},
							plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
						}},
						Check: resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
					},
				},
			})
		})
	}
}

// Fails if a 200 whose body is not JSON (a proxy's page) is taken for success
// with an empty or invented member, if the new role is saved although the
// answer does not prove it, or if applying again does not settle it. The role
// WAS changed here, so the next refresh must find viewer in the state and admin
// in the API, and then have nothing left to write.
func TestMemberResource_RoleChangeAnsweredWithoutJSONKeepsTheOldState(t *testing.T) {
	api := setupFake(t)
	var id, route string
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: memberHCL("alice@example.com", "viewer"), Check: saveMemberID(&id)},
			{
				PreConfig: func() {
					route = "PUT /organizations/" + testOrg + "/members/" + id
					api.Handlers[route] = func(w http.ResponseWriter, _ *http.Request) {
						api.SetMemberRole(testOrg, id, "admin")
						w.Header().Set("Content-Type", "text/html")
						_, _ = w.Write([]byte("<html>gateway</html>"))
					}
					seen = len(api.Requests())
				},
				Config: memberHCL("alice@example.com", "admin"),
				ExpectError: summaryThenDetail("Norkeel API accepted the role change but returned no usable body",
					"The role was probably changed, but state still holds the previous one: apply again"),
			},
			{
				PreConfig: func() {
					delete(api.Handlers, route)
					if got := memberCalls(api, seen); got != "GET,PUT" {
						t.Errorf("the role change did %q, want GET,PUT", got)
					}
					seen = len(api.Requests())
				},
				Config: memberHCL("alice@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					roleDrift{"viewer->admin"},
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
					resource.TestCheckResourceAttr(memberResource, "role", "admin"),
					func(*terraform.State) error {
						if w := memberWrites(api, seen); len(w) != 0 {
							return fmt.Errorf("applying again wrote %v, want nothing", w)
						}
						return nil
					},
				),
			},
		},
	})
}

// ---------------------------------------------------------------- making an owner

// Fails if any plan that would make someone an owner gets past the plan: a new
// member, another role changed to owner, an owner's address changed (a
// replacement deletes first and adds a new owner after), a tainted owner (the
// same), or an owner who was demoted in the Bridge. In each of them nothing may
// be written. PlanOnly makes the PLAN the thing that fails; the same
// configuration is applied after it, because that is where a DELETE would be.
func TestMemberResource_APlanThatMakesAnOwnerIsRefusedAndWritesNothing(t *testing.T) {
	refused := summaryThenDetail(ownerRefusedSummary,
		"An API token may not add an owner or change a member's role to owner.",
		"Add the person with another role, let them accept, and make them an owner in the Bridge (Team & Access).",
		"import it if it is not in the state yet.",
		"A destroy plans the configuration first and is refused too: set another role, then destroy.")
	for name, c := range map[string]struct {
		seedRole string // "" seeds nobody: the plan is a create
		config   string
		taint    bool
		before   func(api *fakeapi.Server, id string)
		roles    map[string]string // what the API must still hold
	}{
		"a new member": {
			config: memberHCL("alice@example.com", "owner"),
			roles:  map[string]string{"other@example.com": "owner"},
		},
		"viewer to owner": {
			seedRole: "viewer", config: memberHCL("alice@example.com", "owner"),
			roles: map[string]string{"other@example.com": "owner", "alice@example.com": "viewer"},
		},
		"admin to owner": {
			seedRole: "admin", config: memberHCL("alice@example.com", "owner"),
			roles: map[string]string{"other@example.com": "owner", "alice@example.com": "admin"},
		},
		"another address and owner": {
			seedRole: "admin", config: memberHCL("bob@example.com", "owner"),
			roles: map[string]string{"other@example.com": "owner", "alice@example.com": "admin"},
		},
		"another address for an owner": {
			seedRole: "owner", config: memberHCL("bob@example.com", "owner"),
			roles: map[string]string{"other@example.com": "owner", "alice@example.com": "owner"},
		},
		"a tainted owner": {
			seedRole: "owner", config: memberHCL("alice@example.com", "owner"), taint: true,
			roles: map[string]string{"other@example.com": "owner", "alice@example.com": "owner"},
		},
		"an owner who was demoted in the Bridge": {
			seedRole: "owner", config: memberHCL("alice@example.com", "owner"),
			before: func(api *fakeapi.Server, id string) { api.SetMemberRole(testOrg, id, "admin") },
			roles:  map[string]string{"other@example.com": "owner", "alice@example.com": "admin"},
		},
		"an owner who was removed in the Bridge": {
			seedRole: "owner", config: memberHCL("alice@example.com", "owner"),
			before: func(api *fakeapi.Server, id string) { api.RemoveMember(testOrg, id) },
			roles:  map[string]string{"other@example.com": "owner"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := setupFake(t)
			seedOwner(t, api, "other@example.com") // so the last-owner check never hides the refusal
			var id string
			var steps []resource.TestStep
			if c.seedRole != "" {
				id = api.SeedMember(testOrg, "alice@example.com", c.seedRole)
				api.AcceptMember(testOrg, id)
				steps = append(steps, resource.TestStep{
					ResourceName: memberResource, ImportState: true, ImportStatePersist: true,
					Config: memberHCL("alice@example.com", c.seedRole), ImportStateId: id,
				})
			}
			var taint []string
			if c.taint {
				taint = []string{memberResource}
			}
			nothingWritten := func(t *testing.T) {
				t.Helper()
				if w := memberWrites(api, 0); len(w) != 0 {
					t.Errorf("wrote %v, want nothing", w)
				}
				if got := api.MemberRoles(testOrg); fmt.Sprint(got) != fmt.Sprint(c.roles) {
					t.Errorf("fake members = %v, want %v", got, c.roles)
				}
			}
			steps = append(steps,
				resource.TestStep{
					PreConfig: func() {
						if c.before != nil {
							c.before(api, id)
						}
					},
					Taint: taint, Config: c.config, PlanOnly: true, ExpectError: refused,
				},
				resource.TestStep{Config: c.config, ExpectError: refused},
				// Without the resource the teardown has nothing of ours to refuse;
				// this step's own DELETE comes after the check.
				resource.TestStep{PreConfig: func() { nothingWritten(t) }, Config: providerOnlyHCL},
			)
			resource.UnitTest(t, resource.TestCase{IsUnitTest: true, ProtoV6ProviderFactories: factories(), Steps: steps})
		})
	}
}

// unknownRoleHCL takes the role from another resource of the same run, so the
// plan cannot know it.
func unknownRoleHCL(email, role string) string {
	return fmt.Sprintf(`
provider "norkeel" {}
resource "terraform_data" "role" { input = %q }
resource "norkeel_organization_member" "m" {
  email = %q
  role  = terraform_data.role.output
}
`, role, email)
}

// Fails if a role the plan cannot know yet escapes the refusal: once it turns
// out to be owner, the apply must stop before the POST or the PUT. Any other
// role must work as usual.
func TestMemberResource_ARoleKnownOnlyAtApplyIsCheckedBeforeTheWrite(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		api := setupFake(t)
		resource.UnitTest(t, resource.TestCase{
			IsUnitTest:               true,
			ProtoV6ProviderFactories: factories(),
			Steps: []resource.TestStep{
				{Config: unknownRoleHCL("alice@example.com", "owner"), ExpectError: loose(ownerRefusedSummary)},
				{
					PreConfig: func() {
						if w := memberWrites(api, 0); len(w) != 0 {
							t.Errorf("wrote %v, want nothing", w)
						}
					},
					Config: unknownRoleHCL("alice@example.com", "viewer"),
					Check:  resource.TestCheckResourceAttr(memberResource, "role", "viewer"),
				},
			},
		})
	})
	t.Run("update", func(t *testing.T) {
		api := setupFake(t)
		var id string
		var seen int
		resource.UnitTest(t, resource.TestCase{
			IsUnitTest:               true,
			ProtoV6ProviderFactories: factories(),
			Steps: []resource.TestStep{
				{Config: memberHCL("alice@example.com", "viewer"), Check: saveMemberID(&id)},
				{
					PreConfig:   func() { seen = len(api.Requests()) },
					Config:      unknownRoleHCL("alice@example.com", "owner"),
					ExpectError: loose(ownerRefusedSummary),
				},
				{
					PreConfig: func() {
						if w := memberWrites(api, seen); len(w) != 0 {
							t.Errorf("wrote %v, want nothing", w)
						}
					},
					Config: unknownRoleHCL("alice@example.com", "admin"),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
						resource.TestCheckResourceAttr(memberResource, "role", "admin"),
						func(*terraform.State) error {
							if w := strings.Join(memberWrites(api, seen), ","); w != "PUT" {
								return fmt.Errorf("wrote %q, want one PUT", w)
							}
							return nil
						},
					),
				},
			},
		})
	})
}

// Fails if a new address is planned while the role is not known yet: Terraform
// removes the old membership first and plans the new one only after that, so a
// role that turned out to be owner would cost the old member their membership
// and add nobody. The plan must be refused whoever the old member is, with
// nothing written, and the same change must go through once the role is known.
func TestMemberResource_ANewAddressNeedsARoleThePlanKnows(t *testing.T) {
	refused := summaryThenDetail("The role must be known before the membership is replaced",
		"Changing the email removes the membership and adds a new one.",
		"Apply what the role depends on first, or change the email in a later apply.")
	for _, old := range []string{"viewer", "owner"} {
		for _, role := range []string{"owner", "admin"} {
			t.Run(old+" replaced with "+role, func(t *testing.T) {
				api := setupFake(t)
				seedOwner(t, api, "other@example.com")
				id := api.SeedMember(testOrg, "alice@example.com", old)
				api.AcceptMember(testOrg, id)
				steps := []resource.TestStep{
					{
						ResourceName: memberResource, ImportState: true, ImportStatePersist: true,
						Config: memberHCL("alice@example.com", old), ImportStateId: id,
					},
					{Config: unknownRoleHCL("bob@example.com", role), PlanOnly: true, ExpectError: refused},
					{Config: unknownRoleHCL("bob@example.com", role), ExpectError: refused},
					{
						PreConfig: func() {
							if w := memberWrites(api, 0); len(w) != 0 {
								t.Errorf("wrote %v, want nothing", w)
							}
							if got := api.MemberRoles(testOrg); len(got) != 2 || got["alice@example.com"] != old {
								t.Errorf("fake members = %v, want alice still %s", got, old)
							}
						},
						Config: providerOnlyHCL,
					},
				}
				if role != "owner" {
					// The advice in the refusal: first what the role depends on.
					steps = append(steps[:3],
						resource.TestStep{
							PreConfig: steps[3].PreConfig,
							Config:    unknownRoleHCL("alice@example.com", role),
						},
						resource.TestStep{
							Config: unknownRoleHCL("bob@example.com", role),
							ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
								plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionReplace),
							}},
							Check: func(*terraform.State) error {
								if w := strings.Join(memberWrites(api, 0), ","); w != "PUT,DELETE,POST" {
									return fmt.Errorf("wrote %q, want PUT (the role), then DELETE,POST (the address)", w)
								}
								if got := api.MemberRoles(testOrg); len(got) != 2 || got["bob@example.com"] != role {
									return fmt.Errorf("fake members = %v, want bob as %s", got, role)
								}
								return nil
							},
						})
				}
				resource.UnitTest(t, resource.TestCase{IsUnitTest: true, ProtoV6ProviderFactories: factories(), Steps: steps})
			})
		}
	}
}

// Fails if a destroy does what the refusal and the documentation say it does
// not: while the configuration asks for an owner who is not one, Terraform plans
// it first, so the destroy is refused and removes nobody. With another role in
// the configuration the same destroy works.
func TestMemberResource_ADestroyIsRefusedWhileTheConfigurationMakesAnOwner(t *testing.T) {
	api := setupFake(t)
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: memberHCL("alice@example.com", "viewer")},
			{
				PreConfig:   func() { seen = len(api.Requests()) },
				Config:      memberHCL("alice@example.com", "owner"),
				Destroy:     true,
				ExpectError: loose(ownerRefusedSummary),
			},
			{
				PreConfig: func() {
					if w := memberWrites(api, seen); len(w) != 0 {
						t.Errorf("the refused destroy wrote %v", w)
					}
				},
				Config:  memberHCL("alice@example.com", "viewer"),
				Destroy: true,
			},
		},
	})
	if got := api.MemberRoles(testOrg); len(got) != 0 {
		t.Fatalf("fake members = %v, want none after the destroy", got)
	}
}

// Fails if the documented way to an owner does not work: add the person with
// another role, let them accept, make them an owner in the Bridge, then write
// owner in the configuration. The last step must plan nothing and write
// nothing, and the owner must stay manageable (demoted in place, destroyed).
func TestMemberResource_AMemberMadeAnOwnerInTheBridgePlansNothing(t *testing.T) {
	api := setupFake(t)
	seedOwner(t, api, "other@example.com")
	var id string
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: memberHCL("alice@example.com", "admin"), Check: saveMemberID(&id)},
			{
				PreConfig: func() {
					api.AcceptMember(testOrg, id)
					api.SetMemberRole(testOrg, id, "owner")
					seen = len(api.Requests())
				},
				Config: memberHCL("alice@example.com", "owner"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(memberResource, "role", "owner"),
					resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
				),
			},
			{
				PreConfig: func() {
					if w := memberWrites(api, seen); len(w) != 0 {
						t.Errorf("an owner who is one already made Terraform write %v", w)
					}
					seen = len(api.Requests())
				},
				Config: memberHCL("alice@example.com", "viewer"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPtr(memberResource, "id", &id),
					resource.TestCheckResourceAttr(memberResource, "role", "viewer"),
					func(*terraform.State) error {
						if got := memberCalls(api, seen); got != "GET,PUT" {
							return fmt.Errorf("the demotion did %q, want GET,PUT (the API checks the last owner itself)", got)
						}
						return nil
					},
				),
			},
		},
	})
}

// Fails if an owner in the state cannot be imported, or needs a write, or
// cannot be destroyed while another owner who has accepted remains.
func TestMemberResource_AnExistingOwnerIsImportedAndDestroyed(t *testing.T) {
	api := setupFake(t)
	api.SetLastOwnerEnforced(testOrg)
	seedOwner(t, api, "other@example.com")
	id := seedOwner(t, api, "boss@example.com")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			importOwner("boss@example.com", id),
			{
				Config: memberHCL("boss@example.com", "owner"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: resource.TestCheckResourceAttr(memberResource, "role", "owner"),
			},
			{
				Config: providerOnlyHCL,
				Check: func(*terraform.State) error {
					if w := strings.Join(memberWrites(api, 0), ","); w != "DELETE" {
						return fmt.Errorf("wrote %q over the whole test, want the one DELETE", w)
					}
					if got := api.MemberRoles(testOrg); len(got) != 1 || got["other@example.com"] != "owner" {
						return fmt.Errorf("fake members = %v, want only the other owner", got)
					}
					return nil
				},
			},
		},
	})
}

// Fails if an owner's address cannot be changed to a person with a lower role
// while another owner remains: the refusal is about making an owner only.
func TestMemberResource_ReplacingAnOwnerWithALowerRoleIsDeleteThenPost(t *testing.T) {
	api := setupFake(t)
	seedOwner(t, api, "other@example.com")
	id := seedOwner(t, api, "boss@example.com")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			importOwner("boss@example.com", id),
			{
				Config: memberHCL("deputy@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionReplace),
				}},
				Check: func(s *terraform.State) error {
					if w := strings.Join(memberWrites(api, 0), ","); w != "DELETE,POST" {
						return fmt.Errorf("wrote %q, want DELETE,POST", w)
					}
					if memberID(s) == id {
						return fmt.Errorf("the new person kept the owner's membership id %s", id)
					}
					return nil
				},
			},
		},
	})
}

// ---------------------------------------------------------------- the last owner

// Fails if demoting the last owner is not the API's decision (one PUT, no list
// before it), if its 409 has another summary than the provider's own refusal,
// if the state loses the owner role, or if the demotion does not go through
// once another owner has accepted. An owner who has NOT accepted is not enough.
func TestMemberResource_DemotingTheLastOwnerIsRefusedByTheAPIAndKeepsTheRole(t *testing.T) {
	api := setupFake(t)
	id := seedOwner(t, api, "boss@example.com")
	pending := api.SeedMember(testOrg, "invited-owner@example.com", "owner")
	refused := summaryThenDetail("Cannot remove or demote the organization's last owner",
		"The organization's last owner who can sign in cannot be removed or demoted",
		"An owner signed in to the Bridge makes another member an owner; then apply again.")
	var seen int
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			importOwner("boss@example.com", id),
			{
				PreConfig:   func() { seen = len(api.Requests()) },
				Config:      memberHCL("boss@example.com", "admin"),
				ExpectError: refused,
			},
			{
				PreConfig: func() {
					if got := memberCalls(api, seen); got != "GET,PUT" {
						t.Errorf("the refused demotion did %q, want GET,PUT", got)
					}
					if got := api.MemberRoles(testOrg)["boss@example.com"]; got != "owner" {
						t.Errorf("fake role = %q, want owner", got)
					}
				},
				Config: memberHCL("boss@example.com", "owner"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					roleDrift{""}, plancheck.ExpectEmptyPlan(),
				}},
			},
			{
				PreConfig: func() {
					api.AcceptMember(testOrg, pending)
					seen = len(api.Requests())
				},
				Config: memberHCL("boss@example.com", "admin"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(memberResource, "id", id),
					resource.TestCheckResourceAttr(memberResource, "role", "admin"),
					func(*terraform.State) error {
						if got := memberCalls(api, seen); got != "GET,PUT" {
							return fmt.Errorf("the demotion did %q, want GET,PUT", got)
						}
						return nil
					},
				),
			},
		},
	})
}

// Fails if the API's refusal is lost when the provider's own check passes: the
// only other owner has not accepted, which the member list does not stop, so
// the DELETE is sent, answered with 409 last_owner, and the owner stays in the
// state and in the organization.
func TestMemberResource_RemovingTheLastOwnerWhoAcceptedSurfacesTheAPIRefusal(t *testing.T) {
	api := setupFake(t)
	api.SetLastOwnerEnforced(testOrg)
	id := seedOwner(t, api, "boss@example.com")
	pending := api.SeedMember(testOrg, "invited-owner@example.com", "owner")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			importOwner("boss@example.com", id),
			{
				Config: providerOnlyHCL,
				ExpectError: summaryThenDetail("Cannot remove or demote the organization's last owner",
					"The organization's last owner who can sign in cannot be removed or demoted",
					"An owner signed in to the Bridge makes another member an owner; then apply again."),
			},
			{
				PreConfig: func() {
					if w := strings.Join(memberWrites(api, 0), ","); w != "DELETE" {
						t.Errorf("wrote %q, want the one DELETE the API refused", w)
					}
					if got := api.MemberRoles(testOrg)["boss@example.com"]; got != "owner" {
						t.Errorf("fake role = %q, want owner", got)
					}
					api.AcceptMember(testOrg, pending) // lets the teardown destroy pass
				},
				Config: memberHCL("boss@example.com", "owner"), PlanOnly: true, ExpectNonEmptyPlan: false,
			},
		},
	})
}

// ---------------------------------------------------------------- email case

// Fails if a member whose address the API stores with capitals is planned for
// replacement (they would lose access over a letter's case), or if a role
// change of that member saves the address as the API writes it, which Terraform
// reports as an inconsistent result.
func TestMemberResource_AnAddressStoredWithCapitalsIsKeptInLowerCase(t *testing.T) {
	api := setupFake(t)
	id := api.SeedMember(testOrg, "Anna@Example.com", "viewer")
	api.AcceptMember(testOrg, id)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				ResourceName: memberResource, ImportState: true, ImportStatePersist: true,
				Config: memberHCL("anna@example.com", "viewer"), ImportStateId: id,
				ImportStateCheck: func(is []*terraform.InstanceState) error {
					if got := is[0].Attributes["email"]; got != "anna@example.com" {
						return fmt.Errorf("imported email = %q, want it in lower case", got)
					}
					return nil
				},
			},
			{
				Config: memberHCL("anna@example.com", "viewer"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
			},
			{
				Config: memberHCL("anna@example.com", "admin"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(memberResource, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(memberResource, "id", id),
					resource.TestCheckResourceAttr(memberResource, "email", "anna@example.com"),
					func(*terraform.State) error {
						if w := strings.Join(memberWrites(api, 0), ","); w != "PUT" {
							return fmt.Errorf("wrote %q, want one PUT", w)
						}
						if got := api.MemberRoles(testOrg); len(got) != 1 || got["Anna@Example.com"] != "admin" {
							return fmt.Errorf("fake members = %v, want Anna@Example.com as admin", got)
						}
						return nil
					},
				),
			},
		},
	})
}
