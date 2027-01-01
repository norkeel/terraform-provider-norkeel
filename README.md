# Terraform / OpenTofu provider for Norkeel

Manage [Norkeel](https://bridge.norkeel.com) managed Kubernetes clusters, node pools,
network policy, kubeconfigs for kubectl through the Norkeel API, organization membership, webhooks, the container registry and the billing
budget as code. The provider works with **Terraform 1.5+** and **OpenTofu 1.6+** and is
published under the same address, `norkeel/norkeel`, on both registries.

> **Coming from `plane-shift/aether`?** That is this provider's former address (0.1.x, with
> `aether_*` resources). It gets no new releases, and the Terraform Registry no longer lists
> it. Moving recreates nothing: see the [migration guide](docs/guides/migrating-from-plane-shift-aether.md).

Full documentation for every resource and data source is in [`docs/`](docs/index.md)
(rendered on the Terraform and OpenTofu registries).

## Install

```hcl
terraform {
  required_providers {
    norkeel = {
      source  = "norkeel/norkeel"
      version = "~> 0.2"
    }
  }
}

provider "norkeel" {
  # api_token defaults to NORKEEL_API_TOKEN (AETHER_API_TOKEN is still read)
}
```

`terraform init` resolves the address on `registry.terraform.io`; `tofu init` resolves the
same address on `registry.opentofu.org`. No other change is needed to switch engines.

## Prerequisite: an API token

Create an API token in the Bridge, the Norkeel web console at [bridge.norkeel.com](https://bridge.norkeel.com) (Settings → API Tokens). Choose the role **Admin** (the default): the provider manages members, and an admin token is the only role that may. Pass it as
`api_token` or `NORKEEL_API_TOKEN`. A token belongs to one organization, and the provider
manages that organization's resources (`organization_id` is resolved from the token; setting
it explicitly is validated against the token). Tokens are created and revoked in the Bridge
only — there is deliberately no `norkeel_api_token` resource.

Only an organization **owner** can create an API token. The API enforces organization roles:
a token acts with the role chosen when it is created (Viewer, Member or Admin; Admin is the
default). The provider needs an Admin token because it manages members: it may add members with
any role except `owner`, change roles, and demote or remove owners — except the last owner
(`409 last_owner`). Only an owner signed in to the Bridge can make someone an owner. A token is
not tied to the member who created it, so after removing or demoting an owner, revoke the tokens
they created. Refusals surface as `The API token's organization role does not allow this operation`
(`403 insufficient_role`; use an API token with the Admin role) or `API tokens cannot perform
this operation` (`403 token_not_permitted`), with the API message and request id in the detail.

## Endpoint

| Environment | `endpoint` / `NORKEEL_ENDPOINT`        |
|-------------|---------------------------------------|
| Production  | `https://api.norkeel.com` (default)   |
| Dev         | `https://dev.api.norkeel.com`         |

The endpoint must be `https` (plain `http` is accepted only for a loopback host) because the
token is sent on every request.

## Service status

Platform incidents and maintenance are published at [status.norkeel.com](https://status.norkeel.com). Check it before opening a support ticket when the API returns 5xx responses.

## ⚠ State contains secrets

Terraform/OpenTofu state stores, in plain text: the cluster admin kubeconfig
(`data.norkeel_kubeconfig`), the kubeconfigs of `norkeel_api_kubeconfig`, registry robot-account secrets, the registry's default robot
credential (`norkeel_registry.robot_secret`) and webhook signing secrets. Use an encrypted
remote backend with restricted access, and never commit state files.

## Measured platform behaviours

The provider was built against measured API behaviour, not only the OpenAPI document. Read
the resource page before relying on these:

- **`norkeel_cluster`** — `public_endpoint` defaults to `true` and bills one public IP per month;
  `false` makes a private cluster, reached with `norkeel_api_kubeconfig`.
- **`norkeel_api_kubeconfig`** — each one mints its own token, revoked on destroy; a token revoked
  elsewhere or expired is replaced on the next apply.
- **`norkeel_node_pool`** — a vCPU/memory budget with max above min makes the pool autoscaling
  (hourly billing); `name`, `vcpus`, `memory_gb`, `disk_gb` replace the pool;
  `drain_timeout_seconds` cannot be removed once set (taint to recreate).
- **`norkeel_cluster_network`** — creating it overwrites any policy set in the Bridge; destroying it opens
  the endpoint to every source address.
- **`norkeel_organization`** — import-only.
- **`norkeel_organization_member`** — a new member has no access until they sign in to the Bridge
  and accept. A `role` change keeps the membership; an `email` change replaces it. Only an owner
  signed in to the Bridge can make someone an owner, and the last owner cannot be demoted or
  removed. Emails are compared case-insensitively (a case variant of an existing member is a
  `409`).
- **`norkeel_webhook`** — the secret is returned only on create/rotation; rotate with `rotate_secret`.
- **`norkeel_registry`** — destroying it deletes every robot account; images are deleted only with
  `purge_on_destroy`. Order robot accounts with `depends_on`.
- **`norkeel_registry_cleanup_policy`** — an enabled `delete` policy runs within about a minute of
  apply; start with `protect` or `enabled = false`.
- **`norkeel_billing_budget`** — advisory only; alerts fire once per threshold per month.
- **`data.norkeel_audit_log`** — returns one page (the newest `limit` events).

## Development

Requirements: Go (version from `go.mod`), Terraform and/or OpenTofu for the acceptance tests.

```sh
make lint test docs   # go vet + gofmt, unit tests (-race), regenerate docs/
make build
```

- `docs/` is generated by `tfplugindocs` from the schemas, `templates/` and `examples/`;
  commit the result. CI fails when `make docs` would change it.
- Every example under `examples/` must pass `terraform validate` and `tofu validate` (not yet
  enforced by CI — validate by hand with a local build, see below).
- The API client in `internal/client` is generated from `api/openapi.yaml`, vendored from
  `norkeel/aether-api` at the commit in `OPENAPI_REF`. `make openapi` re-vendors it and
  regenerates the client; it needs an authenticated `gh` CLI and Python 3 with PyYAML
  (`scripts/fetch-openapi.sh <full-sha>` moves the pin).
- `make testacc` runs the acceptance suite against a real environment (`TF_ACC=1`, dev only,
  a dedicated organization and `NORKEEL_API_TOKEN`); it creates and destroys real clusters.
  Set `TF_ACC_TERRAFORM_PATH` (and `TF_ACC_PROVIDER_HOST=registry.opentofu.org`) to run it
  with OpenTofu.

To use a local build, point a CLI config at it:

```hcl
# ~/.terraformrc (Terraform) or ~/.tofurc (OpenTofu)
provider_installation {
  dev_overrides {
    "norkeel/norkeel" = "/path/to/dir/with/terraform-provider-norkeel"
  }
  direct {}
}
```

## CI

- **Build & Test** (`.github/workflows/build-test.yml`) — on every PR and push to `main`:
  generated client up to date, lint, unit tests on a Terraform and an OpenTofu leg, docs up to date.
- **Acceptance** (`acceptance.yml`) — nightly and on demand, against the dev API, both engines,
  one run at a time.
- **Release** (`release.yml`) — on a `v*` tag.

## Release

1. In `CHANGELOG.md`, replace `(Unreleased)` in the version's heading with the release date
   (`YYYY-MM-DD`), and merge to `main` with CI green.
2. Tag that commit: `git tag -a vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`.
3. The release workflow runs GoReleaser: it cross-compiles, zips, writes the `SHA256SUMS` and
   the registry manifest, signs the checksums with the release GPG key (repository secrets
   `GPG_PRIVATE_KEY` and `PASSPHRASE`) and publishes a GitHub release.
4. The Terraform Registry and the OpenTofu Registry pick up the signed GitHub release (the
   public GPG key must be registered with both).

The release workflow writes no release notes (GoReleaser's changelog is disabled): once it has
published the release, paste that version's section of `CHANGELOG.md` into the GitHub release.

## License

Mozilla Public License 2.0 — see [LICENSE](LICENSE).
