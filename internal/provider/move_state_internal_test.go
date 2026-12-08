package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// introducedAfterRename lists the resources added after the move to
// norkeel/norkeel: plane-shift/aether never had them, so there is no aether_<x>
// state to move and they implement no mover.
var introducedAfterRename = map[string]bool{
	"norkeel_api_kubeconfig": true,
}

// Every resource accepts its own aether_<x> state from plane-shift/aether
// and nothing else.
func TestMoveState_EveryResourceAcceptsItsAetherName(t *testing.T) {
	ctx := context.Background()
	for _, newResource := range New("test")().Resources(ctx) {
		r := newResource()
		var meta, legacy resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "norkeel"}, &meta)
		r.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: legacyTypeName}, &legacy)
		if introducedAfterRename[meta.TypeName] {
			if _, ok := r.(resource.ResourceWithMoveState); ok {
				t.Errorf("%s is listed as introduced after the rename but implements a mover", meta.TypeName)
			}
			continue
		}
		t.Run(meta.TypeName, func(t *testing.T) {
			mover, ok := r.(resource.ResourceWithMoveState)
			if !ok {
				t.Fatal("does not implement ResourceWithMoveState")
			}
			movers := mover.MoveState(ctx)
			if len(movers) != 1 {
				t.Fatalf("%d movers, want 1", len(movers))
			}
			var sch resource.SchemaResponse
			r.Schema(ctx, resource.SchemaRequest{}, &sch)
			move := func(typeName, providerAddr string, version int64) resource.MoveStateResponse {
				// As the framework calls it: TargetState carries the schema
				// and a null value.
				resp := resource.MoveStateResponse{TargetState: tfsdk.State{
					Schema: sch.Schema, Raw: tftypes.NewValue(sch.Schema.Type().TerraformType(ctx), nil),
				}}
				// "{}" decodes to an object with every attribute null.
				movers[0].StateMover(ctx, resource.MoveStateRequest{
					SourceTypeName: typeName, SourceProviderAddress: providerAddr,
					SourceSchemaVersion: version, SourceRawState: &tfprotov6.RawState{JSON: []byte("{}")},
				}, &resp)
				return resp
			}

			for _, addr := range []string{"registry.terraform.io/" + legacySource, "registry.opentofu.org/" + legacySource} {
				if resp := move(legacy.TypeName, addr, 0); resp.Diagnostics.HasError() || resp.TargetState.Raw.IsNull() {
					t.Fatalf("move from %s %s: state null=%v, diagnostics %v", addr, legacy.TypeName, resp.TargetState.Raw.IsNull(), resp.Diagnostics)
				}
			}
			for _, skip := range []struct{ typeName, addr string }{
				{legacy.TypeName, "registry.terraform.io/someone/else"},
				{legacy.TypeName, "registry.terraform.io/someone/aether"},
				{legacyTypeName + "_not_this_one", "registry.terraform.io/" + legacySource},
			} {
				if resp := move(skip.typeName, skip.addr, 0); resp.Diagnostics.HasError() || !resp.TargetState.Raw.IsNull() {
					t.Fatalf("move from %s %s was not skipped: %v", skip.addr, skip.typeName, resp.Diagnostics)
				}
			}
			if resp := move(legacy.TypeName, "registry.terraform.io/"+legacySource, sch.Schema.Version+1); !resp.Diagnostics.HasError() {
				t.Fatal("a newer schema version was moved without an error")
			}
		})
	}
}
