package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/norkeel/terraform-provider-norkeel/internal/client"
)

var (
	_ resource.Resource                = &organizationMemberResource{}
	_ resource.ResourceWithConfigure   = &organizationMemberResource{}
	_ resource.ResourceWithImportState = &organizationMemberResource{}
	_ resource.ResourceWithModifyPlan  = &organizationMemberResource{}
	_ resource.ResourceWithMoveState   = &organizationMemberResource{}
)

// memberListPageSize is the page size of the last-owner guard's member list
// (the API's maximum).
const memberListPageSize = 100

// memberListMaxPages bounds the guard's cursor loop (10,000 members), so an
// API that repeated a cursor could not spin it until the context expired.
const memberListMaxPages = 100

// lastOwnerRefusal is the detail of the provider-side last-owner refusal
// (T9-4). The API refuses the same removal with 409 last_owner where it
// enforces organization roles; the provider check stays so the refusal comes
// before any DELETE is sent, and against an API that does not refuse it.
const lastOwnerRefusal = "refusing to remove the last owner: the organization would become unmanageable (making an owner and deleting the organization need an owner login)"

// NewOrganizationMemberResource returns the norkeel_organization_member resource.
func NewOrganizationMemberResource() resource.Resource { return &organizationMemberResource{} }

// MoveState accepts `moved` blocks from the plane-shift/aether name.
func (r *organizationMemberResource) MoveState(ctx context.Context) []resource.StateMover {
	return movedFromAether(ctx, r)
}

// organizationMemberResource manages one membership of the provider's
// organization. A new membership gives no access until the person accepts it in
// the Bridge, so a role change must keep the row: it is a PUT, never a
// replacement. An organization API token with role admin may set every role
// except owner (403 token_not_permitted), and may demote or remove an owner -
// except the last one who can sign in (409 last_owner).
type organizationMemberResource struct{ pd *providerData }

// organizationMemberModel is the norkeel_organization_member state.
type organizationMemberModel struct {
	ID         types.String `tfsdk:"id"`
	Email      types.String `tfsdk:"email"`
	Role       types.String `tfsdk:"role"`
	InvitedBy  types.String `tfsdk:"invited_by"`
	AcceptedAt types.String `tfsdk:"accepted_at"`
	CreatedAt  types.String `tfsdk:"created_at"`
}

// Metadata names the resource norkeel_organization_member.
func (r *organizationMemberResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_organization_member"
}

// Schema defines norkeel_organization_member.
func (r *organizationMemberResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A member of the provider's organization. " +
			"**A new member has no access until they accept.** The person signs in to the Bridge with this email address, which must be verified, and accepts or declines the membership there. Until they accept, `accepted_at` is null. Nobody is emailed, so tell the person yourself. If they decline, the membership is removed and the next plan adds it again. " +
			"Changing `role` updates the membership in place: the person keeps their access and the membership keeps its `id`. Changing `email` replaces the membership, and the person at the new address has to accept it. Destroying the resource removes the membership and leaves the login account in place. " +
			"**Only an organization owner, signed in to the Bridge, can make someone an owner.** A plan that adds a member with role `owner`, or changes another role to `owner`, is refused. To manage an owner here, make the person an owner in the Bridge first, then set `role = \"owner\"`, and import the membership if it is not in the state yet. An owner can be demoted and removed from Terraform. " +
			"Removing or demoting the organization's last `owner`, or the last one who has accepted, is refused (409 `last_owner`), because nobody could manage the owners or delete the organization afterwards. To transfer the ownership, make the new person an owner in the Bridge, then demote or remove the old one here. " +
			"An API token is not tied to the member who created it: after removing or demoting an owner, revoke the API tokens they created in the Bridge (**Settings → API Tokens**). " +
			"Member emails are compared case-insensitively: adding an address that differs from an existing member's only in letter case is refused (409).",
		Attributes: map[string]schema.Attribute{
			"id": immutableComputed("Membership UUID (not a user id). It changes only when the membership is replaced."),
			"email": schema.StringAttribute{Required: true,
				MarkdownDescription: "Login email address of the member, written in lower case (the canonical form the provider manages). The API compares member emails case-insensitively, so an address that differs from an existing member's only in letter case is refused (409). Changing it replaces the membership, except when only the letter case differs, as for an imported member whose address is stored with capitals.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(otherAddress,
					"Replaces the membership when the address is another one, not only written in another letter case.",
					"Replaces the membership when the address is another one, not only written in another letter case.")},
				Validators: []validator.String{memberEmailValidator{}}},
			"role": schema.StringAttribute{Required: true,
				MarkdownDescription: "One of `owner`, `admin`, `member`, `viewer`. Changing it updates the membership in place. " +
					"`owner` is accepted only for a member who is an owner already: an owner signed in to the Bridge makes another owner. The last owner cannot be demoted.",
				Validators: []validator.String{stringvalidator.OneOf("owner", "admin", "member", "viewer")}},
			"invited_by": immutableComputed("UUID of the user who invited the member. Always null for a membership created through the API."),
			// The person can accept between the plan and the apply of a role
			// change, so a null must not be promised as the value after it.
			"accepted_at": schema.StringAttribute{Computed: true,
				MarkdownDescription: "Time the person accepted the membership (RFC 3339). Null until they do, and for some creators of an organization, who never had to.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()}},
			"created_at": immutableComputed("Creation time of the membership (RFC 3339)."),
		},
	}
}

// memberEmailValidator refuses upper-case characters and requires exactly
// one `@`. The API stores the address as written; the provider manages the
// canonical lower-case form so the configuration and the stored address never
// differ only in case (an API that enforces organization roles compares member
// emails case-insensitively, and an older one matched them exactly). No
// normalisation is done.
type memberEmailValidator struct{}

func (memberEmailValidator) Description(context.Context) string {
	return "must be lower-case and contain exactly one @"
}

func (v memberEmailValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (memberEmailValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	s := req.ConfigValue.ValueString()
	if strings.ToLower(s) != s {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid email",
			fmt.Sprintf("%q must be lower-case: the provider manages member addresses in their canonical lower-case form.", s))
	}
	if strings.Count(s, "@") != 1 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid email",
			fmt.Sprintf("%q must contain exactly one @.", s))
	}
}

// otherAddress asks for a replacement unless the planned address is the one in
// state in another letter case: the API compares addresses that way, and a
// replacement would take the person's access away until they accept again.
func otherAddress(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !strings.EqualFold(req.StateValue.ValueString(), req.PlanValue.ValueString())
}

// ModifyPlan refuses to make someone an owner, which the API refuses to every
// API token. Without it a replacement (another email, or a tainted membership)
// would remove the owner first and only then learn that it may not add one.
// Terraform plans the create half of a replacement with a null prior state, so
// the one check covers it. A member who is an owner already plans as usual.
func (r *organizationMemberResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	var planned, prior types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("role"), &planned)...)
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("role"), &prior)...)
	}
	const owner = string(client.MemberRoleOwner)
	if resp.Diagnostics.HasError() || planned.ValueString() != owner || prior.ValueString() == owner {
		return
	}
	resp.Diagnostics.AddAttributeError(path.Root("role"), "Only an owner signed in to the Bridge can make someone an owner",
		"An API token may not add an owner or change a member's role to owner. Nothing was changed. "+
			"Add the person with another role, let them accept, and make them an owner in the Bridge (Team & Access). "+
			"After that, role = \"owner\" here matches the membership; import it if it is not in the state yet.")
}

// Configure receives the provider's client and organization.
func (r *organizationMemberResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.pd = fromProviderData(req.ProviderData, &resp.Diagnostics)
}

// Create adds the membership with one POST of exactly {email, role}.
func (r *organizationMemberResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan organizationMemberModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	body := client.CreateMemberRequest{
		Email: plan.Email.ValueString(),
		Role:  client.CreateMemberRequestRole(plan.Role.ValueString()),
	}
	res, err := r.pd.Client.CreateMemberWithResponse(ctx, r.pd.orgID, body)
	if err != nil {
		resp.Diagnostics.AddError("Cannot add organization member", err.Error())
		return
	}
	if res.StatusCode() != http.StatusCreated {
		addAPIError(&resp.Diagnostics, res.StatusCode(), res.HTTPResponse.Header, res.Body, path.Empty())
		return
	}
	if res.JSON201 == nil {
		resp.Diagnostics.AddError("Norkeel API accepted the member but returned no usable body",
			describeNonJSON(res.HTTPResponse, res.Status())+". The membership was probably created, but it is not recorded in state: import it by its id, or remove it in the Bridge and apply again.")
		return
	}
	flattenMember(res.JSON201, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the membership. 404 (removed, or not this organization's)
// removes it from state; every other failure, a 403 included, is an error and
// keeps state.
func (r *organizationMemberResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state organizationMemberModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Invalid id in state", err.Error())
		return
	}
	g, err := r.pd.Client.GetMemberWithResponse(ctx, r.pd.orgID, id)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read organization member", err.Error())
		return
	}
	switch {
	case g.StatusCode() == http.StatusNotFound:
		resp.State.RemoveResource(ctx)
		return
	case g.StatusCode() != http.StatusOK:
		addAPIError(&resp.Diagnostics, g.StatusCode(), g.HTTPResponse.Header, g.Body, path.Empty())
		return
	case g.JSON200 == nil:
		resp.Diagnostics.AddError("Norkeel API returned no usable organization member", describeNonJSON(g.HTTPResponse, g.Status()))
		return
	}
	flattenMember(g.JSON200, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update changes the role with one PUT of exactly {role}. The membership is
// never removed and added again instead, whatever the API answers: that would
// take the person's access away until they accept again. The API refuses
// demoting the last owner (409 last_owner) inside its own transaction, so
// there is no check before the PUT. An update that changes only the letter
// case of the email sends the role the member already has, which changes
// nothing.
func (r *organizationMemberResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan organizationMemberModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := parseID(plan.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Invalid id in state", err.Error())
		return
	}
	role := client.UpdateMemberRequestRole(plan.Role.ValueString())
	res, err := r.pd.Client.UpdateMemberWithResponse(ctx, r.pd.orgID, id, client.UpdateMemberRequest{Role: &role})
	if err != nil {
		resp.Diagnostics.AddError("Cannot change the organization member's role", err.Error())
		return
	}
	if res.StatusCode() != http.StatusOK {
		addAPIError(&resp.Diagnostics, res.StatusCode(), res.HTTPResponse.Header, res.Body, path.Empty())
		return
	}
	if res.JSON200 == nil {
		resp.Diagnostics.AddError("Norkeel API accepted the role change but returned no usable body",
			describeNonJSON(res.HTTPResponse, res.Status())+". The role was probably changed, but state still holds the previous one: apply again (the change is idempotent).")
		return
	}
	flattenMember(res.JSON200, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete removes the membership. 204 and 404 (already gone) are success.
//
// The last-owner guard (T9-4, amended r1 = T9-14) decides on the LIVE role,
// never the role in state: the member is re-read first (GET), so a membership
// promoted to owner out of band is still guarded even under -refresh=false. A
// 404 on that read means the membership is already gone: success, no DELETE.
//
// For an owner, the guard's member list AND the DELETE run under
// providerData.ownerDeleteMu. Terraform deletes resources in parallel, and
// without the lock two owner deletes in one run (a destroy of a config that
// manages both of the org's owners) would each see the other as "another
// owner" and both succeed, leaving the organization with none. The lock is
// per provider process, i.e. per Terraform run: it cannot serialise against
// the Bridge or a second run - that case is the API's 409 last_owner, which
// addAPIError renders as "Cannot remove the organization's last owner".
// Non-owner deletes take neither the lock nor the list.
func (r *organizationMemberResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state organizationMemberModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := parseID(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("id"), "Invalid id in state", err.Error())
		return
	}
	g, err := r.pd.Client.GetMemberWithResponse(ctx, r.pd.orgID, id)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read organization member for the last-owner check", err.Error())
		return
	}
	switch {
	case g.StatusCode() == http.StatusNotFound:
		return // already gone
	case g.StatusCode() != http.StatusOK:
		addAPIError(&resp.Diagnostics, g.StatusCode(), g.HTTPResponse.Header, g.Body, path.Empty())
		return
	case g.JSON200 == nil:
		resp.Diagnostics.AddError("Norkeel API returned no usable organization member", describeNonJSON(g.HTTPResponse, g.Status()))
		return
	}
	if g.JSON200.Role == client.MemberRoleOwner {
		r.pd.ownerDeleteMu.Lock()
		defer r.pd.ownerDeleteMu.Unlock()
		gone, d := r.guardLastOwner(ctx, id)
		resp.Diagnostics.Append(d...)
		if resp.Diagnostics.HasError() || gone {
			return
		}
	}
	res, err := r.pd.Client.DeleteMemberWithResponse(ctx, r.pd.orgID, id)
	if err != nil {
		resp.Diagnostics.AddError("Cannot remove organization member", err.Error())
		return
	}
	if code := res.StatusCode(); code != http.StatusNoContent && code != http.StatusNotFound {
		addAPIError(&resp.Diagnostics, code, res.HTTPResponse.Header, res.Body, path.Empty())
	}
}

// guardLastOwner lists every member (following next_cursor; a repeated cursor
// or more than memberListMaxPages pages is an error) and refuses with an error when no owner OTHER
// than id exists: an organization without an owner can no longer make one or be
// deleted (the API refuses it too, with 409 last_owner; checking first means no
// DELETE is sent). An owner who has not accepted yet counts here, and the API
// then refuses the DELETE itself. gone reports that the
// membership is already gone - a 404 during the check, or id absent from the
// complete list - so there is nothing to delete and no owner to lose. The
// caller holds providerData.ownerDeleteMu.
func (r *organizationMemberResource) guardLastOwner(ctx context.Context, id client.MemberID) (gone bool, diags diag.Diagnostics) {
	limit := memberListPageSize
	params := &client.ListMembersParams{Limit: &limit}
	seen := false
	cursors := map[string]bool{} // every cursor followed so far
	for page := 1; ; page++ {
		if page > memberListMaxPages {
			diags.AddError("Cannot complete the last-owner check",
				fmt.Sprintf("The member list did not end within %d pages of %d members; the API may be repeating a cursor. The membership was not removed.", memberListMaxPages, memberListPageSize))
			return false, diags
		}
		res, err := r.pd.Client.ListMembersWithResponse(ctx, r.pd.orgID, params)
		if err != nil {
			diags.AddError("Cannot list organization members for the last-owner check", err.Error())
			return false, diags
		}
		switch {
		case res.StatusCode() == http.StatusNotFound:
			return true, diags
		case res.StatusCode() != http.StatusOK:
			addAPIError(&diags, res.StatusCode(), res.HTTPResponse.Header, res.Body, path.Empty())
			return false, diags
		case res.JSON200 == nil:
			diags.AddError("Norkeel API returned no usable member list", describeNonJSON(res.HTTPResponse, res.Status()))
			return false, diags
		}
		for _, m := range res.JSON200.Items {
			if m.Id == id {
				seen = true
			} else if m.Role == client.MemberRoleOwner {
				return false, diags
			}
		}
		next := res.JSON200.NextCursor
		if next == nil || *next == "" {
			break
		}
		cursor, err := parseID(*next)
		if err != nil {
			diags.AddError("Norkeel API returned an unusable member list cursor", err.Error())
			return false, diags
		}
		// A cursor already followed would return the same page again: fail
		// now rather than loop until the page bound.
		if cursors[cursor.String()] {
			diags.AddError("Cannot complete the last-owner check",
				fmt.Sprintf("The member list returned cursor %s a second time, so the list would never end. The membership was not removed.", cursor))
			return false, diags
		}
		cursors[cursor.String()] = true
		params = &client.ListMembersParams{Limit: &limit, Cursor: &cursor}
	}
	if !seen {
		return true, diags
	}
	diags.AddAttributeError(path.Root("role"), "Cannot remove the organization's last owner", lastOwnerRefusal+
		". Make another member an owner first: an owner does that, signed in to the Bridge.")
	return false, diags
}

// ImportState imports a membership by its membership id (canonical UUID
// text; not a user id); Read fills in the rest.
func (r *organizationMemberResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := parseID(req.ID)
	if err != nil || id.String() != req.ID {
		resp.Diagnostics.AddError("Invalid import id",
			fmt.Sprintf("Expected the membership's id as a canonical lower-case UUID (36 characters), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id.String())...)
}

// flattenMember copies an API member into the model. invited_by is absent on
// API-created memberships, and accepted_at until the person accepts; they are
// null then. An email the model already holds in another letter case is kept,
// because the configuration holds the lower-case form (see otherAddress).
func flattenMember(m *client.Member, s *organizationMemberModel) {
	s.ID = types.StringValue(m.Id.String())
	if !strings.EqualFold(s.Email.ValueString(), m.Email) {
		s.Email = types.StringValue(m.Email)
	}
	s.Role = types.StringValue(string(m.Role))
	s.InvitedBy = types.StringNull()
	if m.InvitedBy != nil {
		s.InvitedBy = types.StringValue(m.InvitedBy.String())
	}
	s.AcceptedAt = types.StringNull()
	if m.AcceptedAt != nil {
		s.AcceptedAt = types.StringValue(m.AcceptedAt.Format(time.RFC3339))
	}
	s.CreatedAt = types.StringValue(m.CreatedAt.Format(time.RFC3339))
}
