package fakeapi

import (
	"net/http"
	"strings"
	"testing"
)

func proxyPath(cid string) string { return clustersPath + "/" + cid + "/proxy-kubeconfig" }
func proxyTokenPath(cid, tid string) string {
	return clustersPath + "/" + cid + "/proxy-tokens/" + tid
}

// Each download mints its own token, named in the header; the token reads
// until revoked, and a revoke is 204 then 404.
func TestProxyKubeconfig_MintReadRevoke(t *testing.T) {
	s, cid := newNetworkFake(t)
	first, b1 := call(t, s, http.MethodGet, proxyPath(cid), "")
	second, _ := call(t, s, http.MethodGet, proxyPath(cid), "")
	if first.StatusCode != http.StatusOK || second.StatusCode != http.StatusOK {
		t.Fatalf("downloads = %d, %d; want 200, 200", first.StatusCode, second.StatusCode)
	}
	id1, id2 := first.Header.Get("X-Norkeel-Token-Id"), second.Header.Get("X-Norkeel-Token-Id")
	if id1 == "" || id1 == id2 {
		t.Fatalf("token ids %q, %q: want two different ids", id1, id2)
	}
	if !strings.Contains(string(b1), "apiVersion: v1") || !strings.Contains(string(b1), "/k8s/"+cid) {
		t.Errorf("body is not a proxy kubeconfig for the cluster: %s", b1)
	}
	if got := s.ProxyTokenIDs(); len(got) != 2 {
		t.Errorf("%d live tokens, want 2", len(got))
	}

	resp, b := call(t, s, http.MethodGet, proxyTokenPath(cid, id1), "")
	if body := decode(t, b); resp.StatusCode != http.StatusOK || body["id"] != id1 || body["expires_at"] == nil {
		t.Errorf("GET token = %d %v", resp.StatusCode, body)
	}
	if resp, _ := call(t, s, http.MethodDelete, proxyTokenPath(cid, id1), ""); resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE = %d, want 204", resp.StatusCode)
	}
	if resp, _ := call(t, s, http.MethodGet, proxyTokenPath(cid, id1), ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET after DELETE = %d, want 404", resp.StatusCode)
	}
	if resp, _ := call(t, s, http.MethodDelete, proxyTokenPath(cid, id1), ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("second DELETE = %d, want 404", resp.StatusCode)
	}
}

func TestProxyKubeconfig_Knobs(t *testing.T) {
	s, cid := newNetworkFake(t)
	s.SetProxyDisabled(true)
	if resp, _ := call(t, s, http.MethodGet, proxyPath(cid), ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("disabled download = %d, want 503", resp.StatusCode)
	}
	s.SetProxyDisabled(false)
	s.SetProxyOmitTokenID(true)
	resp, _ := call(t, s, http.MethodGet, proxyPath(cid), "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Norkeel-Token-Id") != "" {
		t.Errorf("download without header = %d, header %q", resp.StatusCode, resp.Header.Get("X-Norkeel-Token-Id"))
	}
	ids := s.ProxyTokenIDs()
	if len(ids) != 1 {
		t.Fatalf("%d live tokens, want 1 (the token is minted even without the header)", len(ids))
	}
	s.RevokeProxyTokenOutOfBand(ids[0])
	if resp, _ := call(t, s, http.MethodGet, proxyTokenPath(cid, ids[0]), ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET after an out-of-band revoke = %d, want 404", resp.StatusCode)
	}
}
