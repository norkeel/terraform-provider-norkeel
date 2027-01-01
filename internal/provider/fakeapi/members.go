package fakeapi

// Member routes of the fake, reproducing what aether-api DOES at 14e9a26 for an
// API token with role admin:
//
//	GET    /organizations/{org}/members         200 {items[], next_cursor?}
//	POST   /organizations/{org}/members         201 Member | 400 | 403 | 409 | 422
//	GET    /organizations/{org}/members/{mid}   200 Member | 404
//	PUT    /organizations/{org}/members/{mid}   200 Member | 400 | 403 | 404 | 409
//	DELETE /organizations/{org}/members/{mid}   204 | 404 | 409
//
// Behaviours that matter and that the fake copies:
//   - POST creates a membership that WAITS for the person: pending is true and
//     accepted_at absent until they accept in the Bridge (AcceptMember). The
//     body is exactly {email, role}, both required; an
//     unknown key is 400. 422 details: email/required/"Email is required",
//     role/required/"Role is required", role/invalid/"Role must be one of:
//     owner, admin, member, viewer". The email is stored VERBATIM and
//     uniqueness is case-INSENSITIVE, as aether-api's organization role
//     enforcement compares member emails (lower(email) on both sides): an
//     address equal to an existing member's in any letter case is 409
//     conflict "Member already exists". Role owner is 403
//     token_not_permitted, decided before the uniqueness check;
//   - the response Member carries id (the membership row id), org_id, email,
//     role, pending, created_at, accepted_at once accepted, and NEVER
//     invited_by (no code path writes it on API-created rows);
//   - PUT changes the role and keeps the row, its id and its acceptance. An
//     invalid role is 400 bad_request. The role the member already has changes
//     nothing and is allowed, owner included; changing another role to owner is
//     403 token_not_permitted; demoting the last owner is ALWAYS 409
//     last_owner, because every API that admits a token here refuses it;
//   - GET/DELETE of a missing member, or another org's member, is 404. DELETE
//     answers 204 and a second DELETE 404. By default DELETE has no
//     last-owner guard (an API that does not refuse it: the provider's own
//     guard is what is under test); SetLastOwnerEnforced turns on the API's
//     409 last_owner refusal;
//   - the list is ordered by id, "id > cursor", limit clamped to 1..100
//     (default 50), and next_cursor (the last id of the page) is emitted
//     whenever the page is FULL - even when nothing follows it (§10).

import (
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	membersPathRE = regexp.MustCompile(`^/organizations/([^/]+)/members$`)
	memberPathRE  = regexp.MustCompile(`^/organizations/([^/]+)/members/([^/]+)$`)
)

var memberRoles = map[string]bool{"owner": true, "admin": true, "member": true, "viewer": true}

type fakeMember struct {
	id, email, role string
	created         int // creation order, for a monotonic created_at
	accepted        bool
}

// memberStore is guarded by the enclosing orgStore.mu.
type memberStore struct {
	byOrg map[string][]*fakeMember
	seq   int

	// forceCursor, keyed by org, when present makes the member list report
	// this value as next_cursor on EVERY page, even an incomplete one,
	// overriding the normal "full page only" rule - see
	// SetRepeatingMemberCursor.
	forceCursor map[string]string

	// lastOwner, keyed by org, makes a DELETE of the org's only owner answer
	// 409 last_owner - see SetLastOwnerEnforced.
	lastOwner map[string]bool
}

// lastOwnerMessage is aether-api's 409 last_owner message
// (internal/api/handler/member.go writeMemberChangeError).
const lastOwnerMessage = "The organization's last owner who can sign in cannot be removed or demoted — add another owner first, and let them accept"

const roleInvalidMessage = "Role must be one of: owner, admin, member, viewer"

// ownerGrantMessage is aether-api's answer to a token that asks for role owner
// (internal/api/handler/role_gate.go writeRoleAboveOwn).
const ownerGrantMessage = "An API token may not make anyone an owner. An owner signs in to the Bridge and does it there"

func (ms *memberStore) add(org, email, role string) *fakeMember {
	if ms.byOrg == nil {
		ms.byOrg = map[string][]*fakeMember{}
	}
	ms.seq++
	m := &fakeMember{id: uuid.NewString(), email: email, role: role, created: ms.seq}
	ms.byOrg[org] = append(ms.byOrg[org], m)
	return m
}

func (ms *memberStore) find(org, id string) (*fakeMember, int) {
	for i, m := range ms.byOrg[org] {
		if m.id == id {
			return m, i
		}
	}
	return nil, -1
}

// otherOwner reports whether org keeps an owner without target. An owner who
// has not accepted counts only when target has not either (aether-api's
// refuseLastOwner).
func (ms *memberStore) otherOwner(org string, target *fakeMember) bool {
	for _, m := range ms.byOrg[org] {
		if m.id != target.id && m.role == "owner" && (m.accepted || !target.accepted) {
			return true
		}
	}
	return false
}

func memberJSON(org string, m *fakeMember) map[string]any {
	created := orgEpoch.Add(time.Duration(m.created) * time.Second)
	out := map[string]any{
		"id": m.id, "org_id": org, "email": m.email, "role": m.role, "pending": !m.accepted,
		"created_at": created.Format(time.RFC3339),
	}
	if m.accepted {
		out["accepted_at"] = created.Add(time.Hour).Format(time.RFC3339)
	}
	return out
}

// SeedMember adds a membership out of band (no request is recorded) and
// returns its id. It applies no validation and no uniqueness check.
func (s *Server) SeedMember(org, email, role string) string {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	return s.orgStore.members.add(org, email, role).id
}

// SeedMemberWithID is SeedMember with a caller-chosen membership id, so a test
// can decide where the row sorts in the id-ordered list (the pagination test
// puts the only "other owner" on the LAST page).
func (s *Server) SeedMemberWithID(org, id, email, role string) {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	s.orgStore.members.add(org, email, role).id = id
}

// SetMemberRole changes a stored member's role out of band (no request is
// recorded), as the Bridge or an owner login could. It reports whether the
// member exists. No validation: any string is stored.
func (s *Server) SetMemberRole(org, id, role string) bool {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	m, _ := s.orgStore.members.find(org, id)
	if m == nil {
		return false
	}
	m.role = role
	return true
}

// AcceptMember accepts a membership out of band (no request is recorded), as
// the person does in the Bridge: pending turns false and accepted_at is set an
// hour after created_at. It reports whether the member exists.
func (s *Server) AcceptMember(org, id string) bool {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	m, _ := s.orgStore.members.find(org, id)
	if m == nil {
		return false
	}
	m.accepted = true
	return true
}

// RemoveMember deletes a membership out of band (no request is recorded).
func (s *Server) RemoveMember(org, id string) {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	if _, i := s.orgStore.members.find(org, id); i >= 0 {
		l := s.orgStore.members.byOrg[org]
		s.orgStore.members.byOrg[org] = append(l[:i:i], l[i+1:]...)
	}
}

// SetRepeatingMemberCursor forces the norkeel_organization_members list to
// report cursor as next_cursor on EVERY page for org, regardless of whether
// the page is full - a fake server contract violation used to prove the
// data source's collectAll pager (a consumer distinct from the Harbor-page
// pager in repositories.go) fails loud on a repeated cursor instead of
// silently truncating the list (ruling T14-15, review r1 M-1). cursor must
// be a UUID the caller controls (e.g. a SeedMemberWithID id), since
// nextUUIDCursor parses next_cursor as one.
func (s *Server) SetRepeatingMemberCursor(org, cursor string) {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	if s.orgStore.members.forceCursor == nil {
		s.orgStore.members.forceCursor = map[string]string{}
	}
	s.orgStore.members.forceCursor[org] = cursor
}

// SetLastOwnerEnforced makes a member DELETE in org answer 409 last_owner
// (and keep the row) when it would remove the org's only owner, as aether-api
// does where it enforces organization roles. The check and the removal happen
// under one lock section, like the API's single write transaction, so it also
// refuses when another owner was removed after the provider's own guard
// listed the members. Other deletes are unaffected.
func (s *Server) SetLastOwnerEnforced(org string) {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	if s.orgStore.members.lastOwner == nil {
		s.orgStore.members.lastOwner = map[string]bool{}
	}
	s.orgStore.members.lastOwner[org] = true
}

// MemberRoles returns email -> role for the org, for assertions on what the
// fake really stored.
func (s *Server) MemberRoles(org string) map[string]string {
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	out := map[string]string{}
	for _, m := range s.orgStore.members.byOrg[org] {
		out[m.email] = m.role
	}
	return out
}

// routeMembers serves the member routes; it reports false when path is not one.
func (s *Server) routeMembers(w http.ResponseWriter, r *http.Request, path string, body []byte) bool {
	var org, mid string
	list := false
	if m := membersPathRE.FindStringSubmatch(path); m != nil {
		org, list = m[1], true
	} else if m := memberPathRE.FindStringSubmatch(path); m != nil {
		org, mid = m[1], m[2]
	} else {
		return false
	}
	if !s.orgAccess(w, org) {
		return true
	}
	if list {
		switch r.Method {
		case http.MethodGet:
			s.listMembers(w, r, org)
		case http.MethodPost:
			s.createMember(w, org, body)
		default:
			apiError(w, http.StatusMethodNotAllowed, "method_not_allowed", "no route "+r.Method+" "+path)
		}
		return true
	}
	switch r.Method {
	case http.MethodGet:
		s.orgStore.mu.Lock()
		m, _ := s.orgStore.members.find(org, mid)
		s.orgStore.mu.Unlock()
		if m == nil {
			apiError(w, http.StatusNotFound, "not_found", "Member not found")
			return true
		}
		writeJSON(w, http.StatusOK, memberJSON(org, m))
	case http.MethodPut:
		s.updateMember(w, org, mid, body)
	case http.MethodDelete:
		// Find AND remove under ONE lock section: two concurrent DELETEs of
		// the same member must yield exactly one 204 and one 404, as the real
		// API's single DELETE ... statement does.
		s.orgStore.mu.Lock()
		m, i := s.orgStore.members.find(org, mid)
		if m != nil && s.orgStore.members.lastOwner[org] && m.role == "owner" && !s.orgStore.members.otherOwner(org, m) {
			s.orgStore.mu.Unlock()
			apiError(w, http.StatusConflict, "last_owner", lastOwnerMessage)
			return true
		}
		if m != nil {
			l := s.orgStore.members.byOrg[org]
			s.orgStore.members.byOrg[org] = append(l[:i:i], l[i+1:]...)
		}
		s.orgStore.mu.Unlock()
		if m == nil {
			apiError(w, http.StatusNotFound, "not_found", "Member not found")
			return true
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		apiError(w, http.StatusMethodNotAllowed, "method_not_allowed", "no route "+r.Method+" "+path)
	}
	return true
}

func (s *Server) updateMember(w http.ResponseWriter, org, mid string, body []byte) {
	var req struct {
		Role *string `json:"role"`
	}
	if !decodeStrict(body, &req) {
		apiError(w, http.StatusBadRequest, "bad_request", "Invalid JSON body")
		return
	}
	if req.Role != nil && !memberRoles[*req.Role] {
		apiError(w, http.StatusBadRequest, "bad_request", roleInvalidMessage)
		return
	}
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	m, _ := s.orgStore.members.find(org, mid)
	if m == nil {
		apiError(w, http.StatusNotFound, "not_found", "Member not found")
		return
	}
	if req.Role != nil && *req.Role != m.role {
		if *req.Role == "owner" {
			apiError(w, http.StatusForbidden, "token_not_permitted", ownerGrantMessage)
			return
		}
		if m.role == "owner" && !s.orgStore.members.otherOwner(org, m) {
			apiError(w, http.StatusConflict, "last_owner", lastOwnerMessage)
			return
		}
		m.role = *req.Role
	}
	writeJSON(w, http.StatusOK, memberJSON(org, m))
}

func (s *Server) createMember(w http.ResponseWriter, org string, body []byte) {
	var req struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decodeStrict(body, &req) {
		apiError(w, http.StatusBadRequest, "bad_request", "Invalid JSON body")
		return
	}
	var details []map[string]any
	if req.Email == "" {
		details = append(details, detail("email", "required", "Email is required"))
	}
	switch {
	case req.Role == "":
		details = append(details, detail("role", "required", "Role is required"))
	case !memberRoles[req.Role]:
		details = append(details, detail("role", "invalid", roleInvalidMessage))
	}
	if details != nil {
		validationError(w, details)
		return
	}
	if req.Role == "owner" {
		apiError(w, http.StatusForbidden, "token_not_permitted", ownerGrantMessage)
		return
	}
	s.orgStore.mu.Lock()
	defer s.orgStore.mu.Unlock()
	for _, m := range s.orgStore.members.byOrg[org] {
		if strings.EqualFold(m.email, req.Email) { // case-insensitive, like lower(email) = lower($2)
			apiError(w, http.StatusConflict, "conflict", "Member already exists")
			return
		}
	}
	m := s.orgStore.members.add(org, req.Email, req.Role)
	writeJSON(w, http.StatusCreated, memberJSON(org, m))
}

func (s *Server) listMembers(w http.ResponseWriter, r *http.Request, org string) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = min(max(n, 1), 100)
		}
	}
	cursor := r.URL.Query().Get("cursor")
	s.orgStore.mu.Lock()
	all := append([]*fakeMember(nil), s.orgStore.members.byOrg[org]...)
	forced, forcedOK := s.orgStore.members.forceCursor[org]
	s.orgStore.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].id < all[j].id })
	items := []map[string]any{}
	var last string
	for _, m := range all {
		if cursor != "" && m.id <= cursor {
			continue
		}
		if len(items) == limit {
			break
		}
		items = append(items, memberJSON(org, m))
		last = m.id
	}
	out := map[string]any{"items": items}
	if forcedOK {
		out["next_cursor"] = forced
	} else if len(items) == limit {
		out["next_cursor"] = last
	}
	writeJSON(w, http.StatusOK, out)
}
