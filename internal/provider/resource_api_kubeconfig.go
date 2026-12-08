package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/norkeel/terraform-provider-norkeel/internal/client"
	"github.com/norkeel/terraform-provider-norkeel/internal/provider/apierr"
	"github.com/norkeel/terraform-provider-norkeel/internal/provider/transport"
)

var (
	_ resource.Resource              = &apiKubeconfigResource{}
	_ resource.ResourceWithConfigure = &apiKubeconfigResource{}
)

// proxyTokenIDHeader is where GET …/proxy-kubeconfig names the token it
// minted into the file (aether-api handler.ProxyTokenIDHeader).
const proxyTokenIDHeader = "X-Norkeel-Token-Id"

// NewAPIKubeconfigResource returns the norkeel_api_kubeconfig resource.
func NewAPIKubeconfigResource() resource.Resource { return &apiKubeconfigResource{} }

// apiKubeconfigResource is one kubeconfig for kubectl through the Norkeel
// API. Every download mints its own cluster-pinned, expiring token, so the
// file is a resource rather than a data source: creating it mints the token,
// Read follows whether the token still works (revoked or expired → removed
// from state, so the next apply mints a new one), and destroying it revokes
// the token. There is no update route and no import: the file exists only in
// the create response.
type apiKubeconfigResource struct{ pd *providerData }

type apiKubeconfigModel struct {
	ID        types.String `tfsdk:"id"`
	ClusterID types.String `tfsdk:"cluster_id"`
	Name      types.String `tfsdk:"name"`
	ExpiresAt types.String `tfsdk:"expires_at"`
	Content   types.String `tfsdk:"content"`
}

func (r *apiKubeconfigResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_api_kubeconfig"
}

func (r *apiKubeconfigResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A kubeconfig for kubectl through the Norkeel API: its server is the Norkeel API, so it reaches a cluster created with `public_endpoint = false` (a private cluster) as well as a public one, subject to the cluster's `norkeel_cluster_network` authorized networks. " +
			"Creating the resource mints a token for this file only: pinned to the cluster, usable for nothing but kubectl, and expiring (90 days by default; see `expires_at`). Destroying it revokes the token. " +
			"A token that is revoked elsewhere (for example under API tokens in the Bridge) or that expires is removed from state on the next refresh, and the next apply creates a new kubeconfig. To renew before expiry, replace it on a schedule, for example with `replace_triggered_by` on a `time_rotating` resource. " +
			"It needs a `member` role or above, and a platform where kubectl through the Norkeel API is enabled. The kubeconfig is a credential: treat the Terraform state as a secret. It cannot be imported.",
		Attributes: map[string]schema.Attribute{
			"id": immutableComputed("Id of the kubeconfig's token, as listed under API tokens."),
			"cluster_id": schema.StringAttribute{Required: true,
				MarkdownDescription: "UUID of the cluster. Changing it replaces the kubeconfig.",
				Validators:          []validator.String{canonicalIDValidator{}},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()}},
			"name":       immutableComputed("Name of the kubeconfig's token (`kubectl-<cluster>-<YYYYMMDD>-<6 hex>`), as listed under API tokens."),
			"expires_at": immutableComputed("When the kubeconfig's token expires (RFC 3339)."),
			"content": schema.StringAttribute{Computed: true, Sensitive: true,
				MarkdownDescription: "The kubeconfig YAML, byte for byte as the API serves it.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		},
	}
}

func (r *apiKubeconfigResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.pd = fromProviderData(req.ProviderData, &resp.Diagnostics)
}

// Create downloads the kubeconfig, takes the token id from the response
// header, then reads the token for its name and expiry. Once the file is in
// hand the token exists, so state is written before any later failure: an
// error after that point leaves the resource tainted, and the next apply
// revokes that token and mints a new one, instead of leaking it.
func (r *apiKubeconfigResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan apiKubeconfigModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterID, ok := parseInputID(path.Root("cluster_id"), plan.ClusterID.ValueString(), &resp.Diagnostics)
	if !ok {
		return
	}
	// Every download mints a token, so the GET must not be replayed: a retry
	// after a 5xx or a lost answer would mint a second token and leak the first.
	hr, err := r.pd.Client.GetProxyKubeconfig(transport.NotIdempotent(ctx), r.pd.orgID, clusterID)
	if err != nil {
		resp.Diagnostics.AddError("Cannot create the kubeconfig", err.Error())
		return
	}
	defer hr.Body.Close()
	// A body that fails to read on a 200 is still a minted token: it is
	// handled below, once the header has named that token.
	body, readProblem := readKubeconfigBody(hr)
	switch {
	case hr.StatusCode == http.StatusOK:
	case readProblem != "":
		resp.Diagnostics.AddError("Cannot create the kubeconfig", readProblem)
		return
	case hr.StatusCode == http.StatusServiceUnavailable:
		e := apierr.Parse(hr.StatusCode, hr.Header, body)
		rid := ""
		if e.RequestID != "" {
			rid = ", request id " + e.RequestID
		}
		resp.Diagnostics.AddError("kubectl through the Norkeel API is not available",
			fmt.Sprintf("The Norkeel API answered 503 (%s%s): kubectl through the Norkeel API is not enabled on this platform, or a service it depends on is down, so it cannot issue this kubeconfig. "+
				"Where it is not enabled, use the `norkeel_kubeconfig` data source for a cluster with a public API endpoint.", apierr.Truncate(e.Message, 200), rid))
		return
	default:
		addAPIError(&resp.Diagnostics, hr.StatusCode, hr.Header, body, path.Empty())
		return
	}

	problem := readProblem
	if problem == "" {
		problem = notKubeconfig(hr, body)
	}
	tokenID, err := parseID(hr.Header.Get(proxyTokenIDHeader))
	if err != nil {
		if problem != "" {
			// Neither a token id nor a kubeconfig: nothing says this answer
			// came from an API that minted anything.
			resp.Diagnostics.AddError("Norkeel API answered 200 without a kubeconfig", problem)
			return
		}
		resp.Diagnostics.AddError("Norkeel API did not name the kubeconfig's token",
			fmt.Sprintf("GET %s returned a kubeconfig without a valid %s header (%q), so its token cannot be tracked or revoked on destroy. "+
				"The API is older than this provider needs. A token named kubectl-<cluster>-<date>-<hex> was minted and is not in state: an admin can revoke it under API tokens in the Bridge.",
				hr.Request.URL, proxyTokenIDHeader, hr.Header.Get(proxyTokenIDHeader)))
		return
	}
	plan.ID = types.StringValue(tokenID.String())
	plan.Name = types.StringNull()
	plan.ExpiresAt = types.StringNull()
	if problem != "" {
		// Keep the token in state (tainted) so the next apply revokes it.
		plan.Content = types.StringNull()
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		title := "Norkeel API answered 200 without a kubeconfig"
		if readProblem != "" {
			title = "Cannot create the kubeconfig"
		}
		resp.Diagnostics.AddError(title, problem+" Its token is kept in state so the next apply revokes it.")
		return
	}
	plan.Content = types.StringValue(string(body))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tok, found, diags := r.readToken(ctx, clusterID, tokenID)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddError("The kubeconfig's token is gone",
			fmt.Sprintf("The Norkeel API minted token %s for this kubeconfig, but it was no longer live right after. The resource is kept as tainted, and the next apply creates a new kubeconfig.", tokenID))
		return
	}
	flattenProxyToken(tok, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read keeps the kubeconfig while its token is live and removes it from state
// once the token is revoked or expired, or the cluster is gone (all 404).
func (r *apiKubeconfigResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state apiKubeconfigModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterID, tokenID, ok := apiKubeconfigIDs(&state, &resp.Diagnostics)
	if !ok {
		return
	}
	tok, found, diags := r.readToken(ctx, clusterID, tokenID)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	flattenProxyToken(tok, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update is unreachable: cluster_id is RequiresReplace and everything else is
// computed. It records the plan so the framework contract holds.
func (r *apiKubeconfigResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan apiKubeconfigModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete revokes the token. 204, and 404 (already revoked or expired and
// cleaned up, or the cluster deleted, which deletes its tokens), are success.
func (r *apiKubeconfigResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state apiKubeconfigModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	clusterID, tokenID, ok := apiKubeconfigIDs(&state, &resp.Diagnostics)
	if !ok {
		return
	}
	res, err := r.pd.Client.RevokeProxyTokenWithResponse(ctx, r.pd.orgID, clusterID, tokenID)
	if err != nil {
		resp.Diagnostics.AddError("Cannot revoke the kubeconfig's token", err.Error())
		return
	}
	switch res.StatusCode() {
	case http.StatusNoContent, http.StatusNotFound:
	default:
		addAPIError(&resp.Diagnostics, res.StatusCode(), res.HTTPResponse.Header, res.Body, path.Empty())
	}
}

// readToken reads the kubeconfig's token: found false on 404.
func (r *apiKubeconfigResource) readToken(ctx context.Context, clusterID client.ClusterID, tokenID client.TokenID) (*client.ProxyToken, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	res, err := r.pd.Client.GetProxyTokenWithResponse(ctx, r.pd.orgID, clusterID, tokenID)
	if err != nil {
		diags.AddError("Cannot read the kubeconfig's token", err.Error())
		return nil, false, diags
	}
	switch {
	case res.StatusCode() == http.StatusNotFound:
		return nil, false, diags
	case res.StatusCode() != http.StatusOK:
		addAPIError(&diags, res.StatusCode(), res.HTTPResponse.Header, res.Body, path.Empty())
		return nil, false, diags
	case res.JSON200 == nil:
		diags.AddError("Norkeel API answered 200 without the token", describeNonJSON(res.HTTPResponse, res.Status()))
		return nil, false, diags
	}
	return res.JSON200, true, diags
}

func flattenProxyToken(tok *client.ProxyToken, m *apiKubeconfigModel) {
	m.Name = types.StringValue(tok.Name)
	m.ExpiresAt = types.StringNull()
	if tok.ExpiresAt != nil {
		m.ExpiresAt = types.StringValue(tok.ExpiresAt.UTC().Format(time.RFC3339))
	}
}

// apiKubeconfigIDs parses the cluster and token ids held in state.
func apiKubeconfigIDs(m *apiKubeconfigModel, diags *diag.Diagnostics) (cluster client.ClusterID, token client.TokenID, ok bool) {
	cluster, err := parseID(m.ClusterID.ValueString())
	if err != nil {
		diags.AddAttributeError(path.Root("cluster_id"), "Invalid cluster_id in state", err.Error())
		return cluster, token, false
	}
	token, err = parseID(m.ID.ValueString())
	if err != nil {
		diags.AddAttributeError(path.Root("id"), "Invalid id in state", err.Error())
		return cluster, token, false
	}
	return cluster, token, true
}
