package provider

// Pins the user-facing descriptions of norkeel_organization_member that
// black-box tests cannot reach (plugin-testing v1.16.0 exposes no schema).
// Named Test_... so `-run organizationMember` matches (Go only treats a name
// as a test if the character after "Test" is not a lowercase letter).

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func memberSchema(t *testing.T) resource.SchemaResponse {
	t.Helper()
	var resp resource.SchemaResponse
	NewOrganizationMemberResource().Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema diagnostics: %v", resp.Diagnostics)
	}
	return resp
}

func memberDescription(t *testing.T) string {
	t.Helper()
	return memberSchema(t).Schema.MarkdownDescription
}

func memberAttributeDescription(t *testing.T, name string) string {
	t.Helper()
	return memberSchema(t).Schema.Attributes[name].GetMarkdownDescription()
}

func wantSentences(t *testing.T, description string, sentences ...string) {
	t.Helper()
	for _, want := range sentences {
		if !strings.Contains(description, want) {
			t.Errorf("the description lacks %q verbatim:\n%s", want, description)
		}
	}
}

// Fails if the resource description stops saying that a new member has no
// access until they accept, where they do that, that nobody is emailed, or what
// declining does: an applied configuration is otherwise easily taken for access.
func Test_organizationMember_DescriptionSaysThatANewMemberHasToAccept(t *testing.T) {
	wantSentences(t, memberDescription(t),
		"**A new member has no access until they accept.** The person signs in to the Bridge with this email address, which must be verified, and accepts or declines the membership there.",
		"Nobody is emailed, so tell the person yourself.",
		"If they decline, the membership is removed and the next plan adds it again.",
		"Destroying the resource removes the membership and leaves the login account in place.")
	wantSentences(t, memberAttributeDescription(t, "accepted_at"), "Null until they do")
}

// Fails if the descriptions stop saying which change keeps the person's access
// (role) and which one takes it away (email).
func Test_organizationMember_DescriptionsSayWhatARoleAndAnEmailChangeDo(t *testing.T) {
	wantSentences(t, memberDescription(t),
		"Changing `role` keeps the membership and the person's access.",
		"Changing `email` replaces the membership, and the person at the new address has to accept it.")
	wantSentences(t, memberAttributeDescription(t, "role"), "Changing it updates the membership in place.")
	wantSentences(t, memberAttributeDescription(t, "email"), "Changing it replaces the membership.")
	wantSentences(t, memberAttributeDescription(t, "id"), "It changes only when the membership is replaced.")
}

// Fails if the descriptions stop saying that only an owner signed in to the
// Bridge can make an owner, or how to manage one here, or bring back a claim
// that was true of an older platform (an API token could add an owner, and
// could not change a role).
func Test_organizationMember_DescriptionsSayWhoCanMakeAnOwner(t *testing.T) {
	desc, role := memberDescription(t), memberAttributeDescription(t, "role")
	wantSentences(t, desc,
		"**Only an owner signed in to the Bridge can make someone an owner.** A plan that adds a member with role `owner`, or changes another role to `owner`, is refused.",
		"To manage an owner here, make the person an owner in the Bridge first, then set `role = \"owner\"`, and import the membership if it is not in the state yet.",
		"`terraform destroy` plans the configuration first and is refused for the same reason: set another role, then destroy.",
		"To transfer the ownership, make the new person an owner in the Bridge, then demote or remove the old one here.")
	wantSentences(t, role, "`owner` is accepted only for a member who is an owner already.")
	for name, d := range map[string]string{"resource": desc, "role": role} {
		for _, retired := range []string{"cannot be undone", "open to no token", "aether-api #"} {
			if strings.Contains(d, retired) {
				t.Errorf("the %s description keeps the retired text %q:\n%s", name, retired, d)
			}
		}
	}
}

// Fails if the resource description stops saying that member emails are
// compared case-insensitively (a case variant of an existing member is
// refused), if the email attribute stops asking for lower case, or if either
// reverts to the retired claim that membership matches the login email exactly.
func Test_organizationMember_DescriptionsStateCaseInsensitiveEmails(t *testing.T) {
	desc := memberDescription(t)
	const want = "Member emails are compared case-insensitively: adding an address that differs from an existing member's only in letter case is refused (409)."
	if !strings.Contains(desc, want) {
		t.Fatalf("resource description lacks the case-insensitive sentence verbatim:\n%s", desc)
	}
	email := memberAttributeDescription(t, "email")
	wantSentences(t, email, "written in lower case")
	for name, d := range map[string]string{"resource": desc, "email": email} {
		if strings.Contains(d, "matches the login email exactly") {
			t.Fatalf("%s description keeps the retired exact-match claim: %s", name, d)
		}
	}
}

// Fails if the resource description drops the instruction to revoke a removed
// or demoted owner's API tokens (a token outlives the membership of whoever
// created it), or the Bridge path where that is done.
func Test_organizationMember_DescriptionTellsToRevokeARemovedOwnersTokens(t *testing.T) {
	wantSentences(t, memberDescription(t),
		"An API token is not tied to the member who created it: after removing or demoting an owner, "+
			"revoke the API tokens they created in the Bridge (**Settings → API Tokens**).")
}

// Fails if the resource description keeps the retired claim that the
// platform has no last-owner guard, or stops naming the refusal, or the case
// in which the other owner has not accepted.
func Test_organizationMember_DescriptionNamesTheLastOwnerRefusal(t *testing.T) {
	desc := memberDescription(t)
	if strings.Contains(desc, "has no guard") || strings.Contains(desc, "has no such guard") {
		t.Fatalf("resource description keeps the retired no-guard claim:\n%s", desc)
	}
	wantSentences(t, desc,
		"Removing or demoting the organization's last `owner`, or the last one who has accepted, is refused (409 `last_owner`)")
}
