package provider_test

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/norkeel/terraform-provider-norkeel/internal/provider/fakeapi"
)

// norkeel_api_kubeconfig (resource_api_kubeconfig.go) against the fake's
// proxy routes (fakeapi/proxy_kubeconfig.go): creating it mints exactly one
// token, refresh follows that token, and destroy revokes it.

const apiKubeconfigResource = "norkeel_api_kubeconfig.k"

func apiKubeconfigHCL(clusterID string) string {
	return `provider "norkeel" {}
resource "norkeel_api_kubeconfig" "k" {
  cluster_id = "` + clusterID + `"
}
`
}

// noLiveProxyTokens is a CheckDestroy: every token the test minted is revoked.
func noLiveProxyTokens(api *fakeapi.Server) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if ids := api.ProxyTokenIDs(); len(ids) != 0 {
			return fmt.Errorf("%d proxy tokens still live after destroy: %v", len(ids), ids)
		}
		return nil
	}
}

// stateIDIsTheOnlyLiveToken checks that create minted exactly one token and
// that state holds its id.
func stateIDIsTheOnlyLiveToken(api *fakeapi.Server) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		ids := api.ProxyTokenIDs()
		if len(ids) != 1 {
			return fmt.Errorf("%d live proxy tokens, want exactly 1: %v", len(ids), ids)
		}
		if got := s.RootModule().Resources[apiKubeconfigResource].Primary.ID; got != ids[0] {
			return fmt.Errorf("id in state = %q, want the minted token %q", got, ids[0])
		}
		return nil
	}
}

func TestAPIKubeconfig_CreateMintsOneTokenAndDestroyRevokesIt(t *testing.T) {
	api := setupFake(t)
	cid := seedCluster(t, api, "c")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		CheckDestroy:             noLiveProxyTokens(api),
		Steps: []resource.TestStep{{
			Config: apiKubeconfigHCL(cid),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectSensitiveValue(apiKubeconfigResource, tfjsonpath.New("content")),
			},
			Check: resource.ComposeAggregateTestCheckFunc(
				stateIDIsTheOnlyLiveToken(api),
				resource.TestCheckResourceAttr(apiKubeconfigResource, "cluster_id", cid),
				resource.TestMatchResourceAttr(apiKubeconfigResource, "content", regexp.MustCompile(`(?s)^apiVersion: v1.*/k8s/`+cid)),
				resource.TestMatchResourceAttr(apiKubeconfigResource, "name", regexp.MustCompile(`^kubectl-`)),
				resource.TestMatchResourceAttr(apiKubeconfigResource, "expires_at", regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`)),
			),
		}, {
			// A second plan is empty: refresh keeps a live token as it is.
			Config:   apiKubeconfigHCL(cid),
			PlanOnly: true,
		}},
	})
}

// A token revoked outside Terraform leaves state on refresh, and the next
// apply mints a new kubeconfig.
func TestAPIKubeconfig_RevokedElsewhereIsRecreated(t *testing.T) {
	api := setupFake(t)
	cid := seedCluster(t, api, "c")
	var first string
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		CheckDestroy:             noLiveProxyTokens(api),
		Steps: []resource.TestStep{{
			Config: apiKubeconfigHCL(cid),
			Check: func(s *terraform.State) error {
				first = s.RootModule().Resources[apiKubeconfigResource].Primary.ID
				return nil
			},
		}, {
			PreConfig: func() { api.RevokeProxyTokenOutOfBand(first) },
			Config:    apiKubeconfigHCL(cid),
			Check: resource.ComposeAggregateTestCheckFunc(
				stateIDIsTheOnlyLiveToken(api),
				func(s *terraform.State) error {
					if id := s.RootModule().Resources[apiKubeconfigResource].Primary.ID; id == first {
						return fmt.Errorf("id is still the revoked token %s", first)
					}
					return nil
				},
			),
		}},
	})
}

// Moving the kubeconfig to another cluster revokes the first token.
func TestAPIKubeconfig_ClusterChangeReplacesAndRevokes(t *testing.T) {
	api := setupFake(t)
	a, b := seedCluster(t, api, "a"), seedCluster(t, api, "b")
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		CheckDestroy:             noLiveProxyTokens(api),
		Steps: []resource.TestStep{
			{Config: apiKubeconfigHCL(a), Check: stateIDIsTheOnlyLiveToken(api)},
			{Config: apiKubeconfigHCL(b), Check: resource.ComposeAggregateTestCheckFunc(
				stateIDIsTheOnlyLiveToken(api),
				resource.TestCheckResourceAttr(apiKubeconfigResource, "cluster_id", b),
			)},
		},
	})
}

func TestAPIKubeconfig_ProxyNotEnabledIsAClearError(t *testing.T) {
	api := setupFake(t)
	cid := seedCluster(t, api, "c")
	api.SetProxyDisabled(true)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config:      apiKubeconfigHCL(cid),
			ExpectError: regexp.MustCompile(`kubectl through the Norkeel API is not\s+available`),
		}},
	})
	if ids := api.ProxyTokenIDs(); len(ids) != 0 {
		t.Errorf("%d tokens minted while the proxy is off", len(ids))
	}
}

// An API that does not name the token is refused: the kubeconfig could not be
// revoked on destroy, so it is not put in state.
func TestAPIKubeconfig_MissingTokenIDIsRefused(t *testing.T) {
	api := setupFake(t)
	cid := seedCluster(t, api, "c")
	api.SetProxyOmitTokenID(true)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config:      apiKubeconfigHCL(cid),
			ExpectError: regexp.MustCompile(`did not name the kubeconfig's\s+token`),
		}},
	})
}

func TestAPIKubeconfig_UnknownClusterIs404(t *testing.T) {
	setupFake(t)
	resource.UnitTest(t, resource.TestCase{
		IsUnitTest:               true,
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{{
			Config:      apiKubeconfigHCL("22222222-2222-4222-8222-222222222222"),
			ExpectError: regexp.MustCompile(`(?i)not found`),
		}},
	})
}
