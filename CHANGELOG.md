# Changelog

Release notes for the GitHub Release are written from this file; GoReleaser's
generated changelog is disabled (`.goreleaser.yml`).

## Unreleased

Needs the platform release that lets people accept a membership in the Bridge.
On an older platform a role change is refused with `403 token_not_permitted`
and nothing is changed.

BREAKING CHANGES:

* resource/norkeel_organization_member: `role = "owner"` is refused when the
  plan would add an owner or make a member one. The platform no longer lets an
  API token do that: make the person an owner in the Bridge, signed in as an
  owner, then import the membership if it is not in the state yet. Owners
  already in the state plan as before, and can be demoted and removed.

ENHANCEMENTS:

* resource/norkeel_organization_member: a `role` change updates the membership
  in place. It used to remove the member and add them again, which now takes
  their access away until they accept again. **Upgrade before you change a
  role**: 0.3.0 and older still replace the membership.
* resource/norkeel_organization_member, data-source/norkeel_organization_members:
  `email` is always in lower case. An imported member whose address is stored
  with capitals is no longer replaced.
* resource/norkeel_organization_member: documents that a new member has no
  access until they sign in to the Bridge and accept, and that `accepted_at` is
  null until then.

## 0.3.0 (2026-12-11)

FEATURES:

* **New resource:** `norkeel_api_kubeconfig`, a kubeconfig for kubectl through
  the Norkeel API. It reaches a private cluster (`public_endpoint = false`) as
  well as a public one. Creating it mints a token for that file only;
  destroying it revokes the token, and a token revoked elsewhere or expired is
  replaced on the next apply. Needs a platform where kubectl through the
  Norkeel API is enabled.

ENHANCEMENTS:

* resource/norkeel_cluster: `public_endpoint = false` is documented as a
  private cluster reached through `norkeel_api_kubeconfig`. The default stays
  `true`.
* resource/norkeel_cluster_network: documents that the authorized networks
  also apply to kubectl through the Norkeel API.

## 0.2.1 (2026-11-30)

NOTES:

* docs: the migration guide now covers Terraform machines without
  `plane-shift/aether` installed; see
  [Installing plane-shift/aether for Terraform](https://github.com/norkeel/terraform-provider-norkeel/blob/main/docs/guides/migrating-from-plane-shift-aether.md#installing-plane-shiftaether-for-terraform).
  No code changes.

## 0.2.0 (2026-11-29)

The provider is now published as `norkeel/norkeel`, from the repository
`norkeel/terraform-provider-norkeel`. `plane-shift/aether` gets no new
releases after 0.1.1, and only the OpenTofu Registry still lists it. Moving a
configuration recreates nothing; see the guide
[Migrating from plane-shift/aether](https://github.com/norkeel/terraform-provider-norkeel/blob/main/docs/guides/migrating-from-plane-shift-aether.md).

BREAKING CHANGES:

* provider: the source address is `norkeel/norkeel` and the provider block is
  `provider "norkeel"`.
* Every resource and data source is renamed from `aether_<name>` to
  `norkeel_<name>`, for example `aether_cluster` to `norkeel_cluster`.
  Attributes, ids and import ids are unchanged.
* provider: the environment variables are `NORKEEL_API_TOKEN`,
  `NORKEEL_ENDPOINT` and `NORKEEL_ORGANIZATION_ID`. The `AETHER_*` names are
  still read when the `NORKEEL_*` one is unset.

ENHANCEMENTS:

* Every resource accepts a `moved` block from its `aether_<name>` address in
  state written by `plane-shift/aether` (Terraform 1.8+ and OpenTofu), so the
  move keeps every object and every value in state, including secrets the API
  returns only on creation.

NOTES:

* The provider's HTTP User-Agent is `terraform-provider-norkeel`.

## 0.1.1 (Unreleased)

This is the last release published as `plane-shift/aether`. The provider moves
to `norkeel/norkeel` (resources `norkeel_*`); this version keeps working, and
moving recreates nothing. See the migration guide:
https://registry.terraform.io/providers/norkeel/norkeel/latest/docs/guides/migrating-from-plane-shift-aether

The Norkeel API now enforces organization roles on every request. No resource,
data source or attribute changes; the provider keeps calling the same routes.

ENHANCEMENTS:

* resource/aether_cluster: `capi_cluster_name` (also on `data.aether_cluster`) is described as the suffixed name the API gives clusters created after 2026-10, `<organization slug>-<name>-<6 random lowercase alphanumerics>`; earlier clusters keep `<organization slug>-<name>`. The API now refuses a new cluster whose organization slug plus name exceeds 22 characters with `422 validation_error` on `name`; existing clusters are unaffected and a rename is not re-checked. Descriptions only, no schema change.
* provider: an API refusal with `403 insufficient_role` is reported as
  `The API token's organization role does not allow this operation`, and
  `403 token_not_permitted` as `API tokens cannot perform this operation`. The
  detail carries the API message and the request id. Other `401`/`403` answers
  keep the generic `Norkeel API rejected the request` diagnostic.
* resource/aether_organization_member: the API's `409 last_owner` on a member
  removal is reported as `Cannot remove the organization's last owner`. The
  provider's own last-owner check still runs before any removal is sent; its
  diagnostic now uses the same summary.

NOTES:

* provider: every plan and apply shows the warning `This provider has moved to
  norkeel/norkeel`, which names the migration guide. It is a warning only;
  nothing is refused. Checks that expect no warnings from a plan must allow it.
* Diagnostics, attribute descriptions and the documentation now say Norkeel
  and the Bridge (the web console) where they said Aether and the portal.
  Wording only: the provider address, the `aether_*` resource and data source
  names and the `AETHER_*` environment variables are unchanged. Checks that
  match diagnostic text (for example `Aether API rejected the request`) must
  be updated.
* provider: the `api_token` description gives the token prefix as `norkeel_`,
  which is what the API issues now. Tokens that start with `aether_` were
  issued before the rename and keep working; the provider does not look at
  the prefix.
* provider: the default `endpoint` is now `https://api.norkeel.com` (was
  `https://api.aetherplatform.cloud`), and the dev API is
  `https://dev.api.norkeel.com`. Both names reach the same API today. The old
  names will answer with a permanent redirect, and the provider refuses to
  follow a redirect because it would send the API token to another host. A
  configuration or an `AETHER_ENDPOINT` that names an old host must be changed
  to the new one, and configurations that set no endpoint need this provider
  version.
* Only an organization owner can create API tokens (the Bridge, Settings → API
  Tokens). An organization token acts with the `admin` role on everything the
  provider manages, may add members with any role (`owner` included) and may
  remove owners except the last one.
* resource/aether_organization_member: member emails are compared
  case-insensitively by the API; adding an address that differs from an
  existing member's only in letter case is refused with `409`. Emails must
  still be written in lower case in configuration.
* An API token is not tied to the member who created it. After removing an
  owner, revoke the API tokens they created.
* docs: the provider index and the README name the service status page,
  [status.norkeel.com](https://status.norkeel.com).

## 0.1.0 (2026-10-12)

First public release on the Terraform Registry and the OpenTofu Registry as
`plane-shift/aether`.
