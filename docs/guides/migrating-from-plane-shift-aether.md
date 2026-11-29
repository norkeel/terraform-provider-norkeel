---
page_title: "Migrating from plane-shift/aether"
subcategory: ""
description: Move a configuration and its state from plane-shift/aether 0.1.x to norkeel/norkeel without recreating anything.
---

# Migrating from plane-shift/aether

Versions 0.1.x of this provider were published as `plane-shift/aether`. From 0.2.0 it is published as `norkeel/norkeel` on the Terraform Registry and the OpenTofu Registry. `plane-shift/aether` gets no new releases. The OpenTofu Registry still lists it, and 0.1.1 there warns on every plan and apply that the provider has moved; the Terraform Registry no longer lists it.

## What changes

| | plane-shift/aether 0.1.x | norkeel/norkeel 0.2+ |
|---|---|---|
| Source address | `plane-shift/aether` | `norkeel/norkeel` |
| Provider block | `provider "aether"` | `provider "norkeel"` |
| Resource and data source names | `aether_cluster`, `data.aether_regions`, … | `norkeel_cluster`, `data.norkeel_regions`, … |
| Environment variables | `AETHER_API_TOKEN`, `AETHER_ENDPOINT`, `AETHER_ORGANIZATION_ID` | `NORKEEL_API_TOKEN`, `NORKEEL_ENDPOINT`, `NORKEEL_ORGANIZATION_ID` |

Nothing else changes: the attributes, ids, import ids and the API are the same. The `AETHER_*` variables are still read when the `NORKEEL_*` ones are unset, so CI secrets can be renamed later.

## Before you start

- Use **Terraform 1.8 or later**, or an **OpenTofu** version that supports `moved` blocks between resource types. Both engines run the move in this provider's test suite. On older versions, see [Without moved blocks](#without-moved-blocks).
- On Terraform, follow [Installing plane-shift/aether for Terraform](#installing-plane-shiftaether-for-terraform) on every machine or CI runner that will run the migration: `init` needs `plane-shift/aether` while the state still names it.
- Run a plan with your current version and make sure it shows no changes, so the migration is the only thing in the next plan.
- Back up the state (`terraform state pull > backup.tfstate`).

## Steps

Commands use `terraform`; with OpenTofu run `tofu` instead.

1. **Change the provider requirement and the provider blocks.**

   ```terraform
   terraform {
     required_providers {
       norkeel = {
         source  = "norkeel/norkeel"
         version = "~> 0.2"
       }
     }
   }

   provider "norkeel" {}
   ```

   Rename provider aliases too: `provider = aether.staging` becomes `provider = norkeel.staging`.

2. **Rename the resource and data source types** in every `.tf` file, including references such as `aether_cluster.prod.id`:

   ```sh
   perl -pi -e 's/\baether_(?=[a-z])/norkeel_/g' *.tf
   ```

   Review the diff: the command also renames anything else that starts with `aether_`, such as a variable named `aether_api_token` and any string value such as `name = "aether_prod"`. A renamed variable is harmless, but a renamed attribute value can make the plan replace or change the object, so revert those.

3. **Add a `moved` block for every managed resource.** Data sources need none. This writes the blocks for the root module into `moved.tf`:

   ```sh
   terraform state list | grep -E '^aether_' | sed -E 's/\[.*\]$//' | sort -u |
     while read -r from; do
       printf 'moved {\n  from = %s\n  to   = %s\n}\n\n' "$from" "norkeel_${from#aether_}"
     done > moved.tf
   ```

   One block per resource covers all of its `count` or `for_each` instances. For a resource declared inside a module (`module.net.aether_cluster_network.this` in the state list), put the block in that module's own files, with addresses relative to the module:

   ```terraform
   moved {
     from = aether_cluster_network.this
     to   = norkeel_cluster_network.this
   }
   ```

4. **Install the new provider:** `terraform init`.

5. **Plan.** Every resource shows `has moved to norkeel_…`, and the plan ends with `0 to add, 0 to change, 0 to destroy`. If anything would be replaced or destroyed, stop and restore the configuration; nothing has been written yet.

6. **Apply** to record the moves in the state.

7. **Check.** `terraform providers` lists no `plane-shift/aether` under "Providers required by state", and `terraform state list | grep aether_` prints nothing.

8. **Clean up.** Keep `moved.tf` until every state that uses this configuration (each workspace and environment) has been applied once with it, then delete it. Delete the local copy of `plane-shift/aether` only once no configuration on that machine still uses it. Rename `AETHER_*` variables to `NORKEEL_*`.

`terraform state replace-provider` is not needed and cannot do this migration on its own: it changes the provider recorded for each resource but not the resource type, and `norkeel/norkeel` has no `aether_*` types. The `moved` blocks change both.

## Without moved blocks

On Terraform 1.5–1.7, or an OpenTofu version that refuses `moved` blocks between resource types, do steps 1, 2 and 4, then move each resource by removing it from the state and importing it under its new name, with `terraform state rm aether_cluster.prod` followed by `terraform import norkeel_cluster.prod <id>` (each resource page gives its import id).

Import reads what the API returns now, so secrets the API returns only on creation are lost from the state: `norkeel_webhook.secret` (set `rotate_secret` to get a new one), `norkeel_registry_robot_account.secret` and `norkeel_registry.robot_username`/`robot_secret`. Prefer upgrading the engine for the migration.

## Installing plane-shift/aether for Terraform

Put the 0.1.0 release archive for Terraform's platform in its local plugin directory:

```sh
os_arch=$(terraform version -json | sed -n 's/.*"platform": *"\([^"]*\)".*/\1/p')
curl -fsSL --create-dirs \
  -o "$HOME/.terraform.d/plugins/registry.terraform.io/plane-shift/aether/terraform-provider-aether_0.1.0_${os_arch}.zip" \
  "https://github.com/norkeel/terraform-provider-aether/releases/download/v0.1.0/terraform-provider-aether_0.1.0_${os_arch}.zip"
```

On Windows the directory is `%APPDATA%\terraform.d\plugins\registry.terraform.io\plane-shift\aether`; in PowerShell:

```powershell
$osArch = (terraform version -json | ConvertFrom-Json).platform
$dir = "$env:APPDATA\terraform.d\plugins\registry.terraform.io\plane-shift\aether"
New-Item -ItemType Directory -Force -Path $dir | Out-Null
Invoke-WebRequest -OutFile "$dir\terraform-provider-aether_0.1.0_$osArch.zip" `
  -Uri "https://github.com/norkeel/terraform-provider-aether/releases/download/v0.1.0/terraform-provider-aether_0.1.0_$osArch.zip"
```

Terraform then installs `plane-shift/aether` from that directory and every other provider from the registry, and checks the archive against the hashes in `.terraform.lock.hcl`. If the lock file has no entry for `plane-shift/aether`, check the archive yourself against `terraform-provider-aether_0.1.0_SHA256SUMS` from the same release. In CI, cache that directory instead of downloading it on every run. If your CLI configuration has a `provider_installation` block, Terraform ignores this directory: add a `filesystem_mirror` for it with `include = ["registry.terraform.io/plane-shift/aether"]`.

## Staying on plane-shift/aether

On OpenTofu, `plane-shift/aether` 0.1.1 keeps working against the API and keeps warning on every plan and apply. On Terraform, migrate: every new machine would need the local copy above. Fixes and new resources ship only in `norkeel/norkeel`.
