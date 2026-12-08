package fakeapi

// kubectl through the Norkeel API, reproducing aether-api (PR #425):
//
//	GET    /organizations/{org}/clusters/{id}/proxy-kubeconfig        200 RAW YAML + X-Norkeel-Token-Id | 404 | 503
//	GET    /organizations/{org}/clusters/{id}/proxy-tokens/{tokenID}  200 {id,name,expires_at[,last_used_at]} | 404
//	DELETE /organizations/{org}/clusters/{id}/proxy-tokens/{tokenID}  204 | 404
//
// Every download mints a NEW token (two downloads are two tokens). A token
// reads 404 once revoked or expired, or when it belongs to another cluster;
// an expired token can still be revoked (204), as the API documents. Unlike
// …/kubeconfig, the download does not depend on the cluster's status.

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	proxyKubeconfigPathRE = regexp.MustCompile(`^/organizations/([^/]+)/clusters/([^/]+)/proxy-kubeconfig$`)
	proxyTokenPathRE      = regexp.MustCompile(`^/organizations/([^/]+)/clusters/([^/]+)/proxy-tokens/([^/]+)$`)
)

// ProxyTokenTTL is how long a fake proxy token lives.
const ProxyTokenTTL = 90 * 24 * time.Hour

type proxyToken struct {
	id, cluster, name string
	expiresAt         time.Time
}

// proxyStore is embedded by value in Server; its zero value is usable.
type proxyStore struct {
	mu       sync.Mutex
	tokens   map[string]*proxyToken // live tokens by id
	disabled bool                   // 503 on the download
	noHeader bool                   // download omits X-Norkeel-Token-Id
	seq      int
}

func (ps *proxyStore) init() {
	if ps.tokens == nil {
		ps.tokens = map[string]*proxyToken{}
	}
}

// SetProxyDisabled makes the download answer 503, as where kubectl through
// the Norkeel API is not enabled.
func (s *Server) SetProxyDisabled(disabled bool) {
	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	s.proxy.disabled = disabled
}

// SetProxyOmitTokenID makes the download omit X-Norkeel-Token-Id, as an API
// older than aether-api #425 does. The token is still minted.
func (s *Server) SetProxyOmitTokenID(omit bool) {
	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	s.proxy.noHeader = omit
}

// ProxyTokenIDs returns the ids of the unrevoked proxy tokens (expired ones
// included, since the API still revokes those), sorted.
func (s *Server) ProxyTokenIDs() []string {
	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	ids := make([]string, 0, len(s.proxy.tokens))
	for id := range s.proxy.tokens {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// RevokeProxyTokenOutOfBand deletes a proxy token, as an admin revoking it
// under API tokens would.
func (s *Server) RevokeProxyTokenOutOfBand(id string) {
	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	delete(s.proxy.tokens, id)
}

func proxyKubeconfigYAML(clusterID, secret string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: norkeel-%s\n  cluster:\n    server: https://api.example.test/k8s/%s\nusers:\n- name: norkeel-%s\n  user:\n    token: %s\n", clusterID, clusterID, clusterID, secret)
}

// routeProxyKubeconfig serves the three routes above; it reports false when
// path is none of them.
func (s *Server) routeProxyKubeconfig(w http.ResponseWriter, r *http.Request, path string) bool {
	var org, cid, tid string
	if m := proxyKubeconfigPathRE.FindStringSubmatch(path); m != nil {
		org, cid = m[1], m[2]
	} else if m := proxyTokenPathRE.FindStringSubmatch(path); m != nil {
		org, cid, tid = m[1], m[2], m[3]
	} else {
		return false
	}
	if !s.orgKnown(org) {
		apiError(w, http.StatusNotFound, "not_found", "organization not found")
		return true
	}
	if !s.clusterInOrg(org, cid) {
		apiError(w, http.StatusNotFound, "not_found", "cluster not found")
		return true
	}

	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	s.proxy.init()
	if tid == "" {
		if r.Method != http.MethodGet {
			apiError(w, http.StatusMethodNotAllowed, "method_not_allowed", "no route "+r.Method+" "+path)
			return true
		}
		if s.proxy.disabled {
			apiError(w, http.StatusServiceUnavailable, "unavailable", "The kubectl platform proxy is not enabled on this environment")
			return true
		}
		s.proxy.seq++
		t := &proxyToken{id: uuid.NewString(), cluster: cid,
			name:      fmt.Sprintf("kubectl-c-20261208-%06x", s.proxy.seq),
			expiresAt: time.Now().UTC().Add(ProxyTokenTTL).Truncate(time.Second)}
		s.proxy.tokens[t.id] = t
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "no-store")
		if !s.proxy.noHeader {
			w.Header().Set("X-Norkeel-Token-Id", t.id)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(proxyKubeconfigYAML(cid, "norkeel_"+t.id)))
		return true
	}

	t, ok := s.proxy.tokens[tid]
	if !ok || t.cluster != cid {
		apiError(w, http.StatusNotFound, "not_found", "Resource not found")
		return true
	}
	switch r.Method {
	case http.MethodGet:
		if !time.Now().Before(t.expiresAt) { // an expired token reads 404 but can still be revoked
			apiError(w, http.StatusNotFound, "not_found", "Resource not found")
			return true
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": t.id, "name": t.name, "expires_at": t.expiresAt.Format(time.RFC3339)})
	case http.MethodDelete:
		delete(s.proxy.tokens, tid)
		w.WriteHeader(http.StatusNoContent)
	default:
		apiError(w, http.StatusMethodNotAllowed, "method_not_allowed", "no route "+r.Method+" "+path)
	}
	return true
}
