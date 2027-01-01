package fakeapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

const membersPath = orgPath + "/members"

func postMember(t *testing.T, s *Server, body string) (*http.Response, map[string]any) {
	t.Helper()
	resp, b := call(t, s, http.MethodPost, membersPath, body)
	return resp, decode(t, b)
}

func detailsOf(m map[string]any) []any { return m["error"].(map[string]any)["details"].([]any) }

func putMember(t *testing.T, s *Server, id, body string) (int, map[string]any) {
	t.Helper()
	resp, b := call(t, s, http.MethodPut, membersPath+"/"+id, body)
	return resp.StatusCode, decode(t, b)
}

func messageOf(m map[string]any) any { return m["error"].(map[string]any)["message"] }

const (
	ownerGrant = "An API token may not make anyone an owner. An owner signs in to the Bridge and does it there"
	lastOwner  = "The organization's last owner who can sign in cannot be removed or demoted — add another owner first, and let them accept"
)

// Fails if POST answers other than 201, echoes the wrong shape, adds a member
// who does not have to accept (pending must be true), or leaks invited_by or
// accepted_at (never written on API-created rows).
func TestMemberPostIs201WithTheExactKeySet(t *testing.T) {
	s := newClusterFake(t)
	resp, m := postMember(t, s, `{"email":"a@x.io","role":"admin"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST = %d %v, want 201", resp.StatusCode, m)
	}
	got := map[string]bool{}
	for k := range m {
		got[k] = true
	}
	for _, k := range []string{"id", "org_id", "email", "role", "pending", "created_at"} {
		if !got[k] {
			t.Fatalf("missing %s: %v", k, m)
		}
		delete(got, k)
	}
	if len(got) != 0 {
		t.Fatalf("extra keys %v in %v: invited_by/accepted_at must never appear", got, m)
	}
	if m["org_id"] != testOrg || m["email"] != "a@x.io" || m["role"] != "admin" || m["pending"] != true {
		t.Fatalf("body = %v", m)
	}
}

// Fails if any of the three 422 shapes drifts from the measured field/code/text.
func TestMemberPostValidationDetails(t *testing.T) {
	for _, c := range []struct{ name, body, field, code, msg string }{
		{"no email", `{"role":"viewer"}`, "email", "required", "Email is required"},
		{"no role", `{"email":"a@x"}`, "role", "required", "Role is required"},
		{"bad role", `{"email":"a@x","role":"root"}`, "role", "invalid", "Role must be one of: owner, admin, member, viewer"},
		{"upper-case role", `{"email":"a@x","role":"Owner"}`, "role", "invalid", "Role must be one of: owner, admin, member, viewer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newClusterFake(t)
			resp, m := postMember(t, s, c.body)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d %v, want 422", resp.StatusCode, m)
			}
			d := detailsOf(m)
			if len(d) != 1 {
				t.Fatalf("details = %v, want exactly one", d)
			}
			f := d[0].(map[string]any)
			if f["field"] != c.field || f["code"] != c.code || f["message"] != c.msg {
				t.Fatalf("detail = %v, want %s/%s/%q", f, c.field, c.code, c.msg)
			}
		})
	}
	s := newClusterFake(t)
	if resp, m := postMember(t, s, `{"email":"a@x","role":"viewer","org_id":"x"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown key = %d %v, want 400", resp.StatusCode, m)
	}
}

// Fails if uniqueness is case-sensitive (aether-api compares member emails
// case-insensitively), if a duplicate in any letter case is anything but 409
// conflict "Member already exists", or if a refused duplicate changes the
// stored row (its address or its role).
func TestMemberDuplicateIsCaseInsensitive409(t *testing.T) {
	for name, dup := range map[string]string{"exact": "alice@x.io", "case variant": "Alice@X.io"} {
		t.Run(name, func(t *testing.T) {
			s := newClusterFake(t)
			postMember(t, s, `{"email":"alice@x.io","role":"member"}`)
			resp, m := postMember(t, s, `{"email":"`+dup+`","role":"admin"}`)
			if resp.StatusCode != http.StatusConflict || errCode(m) != "conflict" || m["error"].(map[string]any)["message"] != "Member already exists" {
				t.Fatalf("duplicate %q = %d %v, want 409 conflict \"Member already exists\"", dup, resp.StatusCode, m)
			}
			if got := s.MemberRoles(testOrg); got["alice@x.io"] != "member" || len(got) != 1 {
				t.Fatalf("stored = %v: the refused duplicate must not have added a row or changed the role", got)
			}
		})
	}
	// The stored address is the one written, not a lowered copy: a member
	// stored with upper case still blocks its lower-case form.
	s := newClusterFake(t)
	s.SeedMember(testOrg, "Bob@X.io", "viewer")
	if resp, m := postMember(t, s, `{"email":"bob@x.io","role":"viewer"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("lower-case form of a stored upper-case address = %d %v, want 409", resp.StatusCode, m)
	}
	if got := s.MemberRoles(testOrg); got["Bob@X.io"] != "viewer" || len(got) != 1 {
		t.Fatalf("stored = %v, want only the verbatim Bob@X.io", got)
	}
}

// Fails if a token can add an owner, if the refusal is not the API's 403, if it
// depends on the address being free, or if it stores anything.
func TestMemberPostOfAnOwnerIs403TokenNotPermitted(t *testing.T) {
	s := newClusterFake(t)
	s.SeedMember(testOrg, "taken@x.io", "viewer")
	for _, email := range []string{"new@x.io", "taken@x.io"} {
		resp, m := postMember(t, s, `{"email":"`+email+`","role":"owner"}`)
		if resp.StatusCode != http.StatusForbidden || errCode(m) != "token_not_permitted" || messageOf(m) != ownerGrant {
			t.Fatalf("POST owner %s = %d %v, want 403 token_not_permitted %q", email, resp.StatusCode, m, ownerGrant)
		}
	}
	if got := s.MemberRoles(testOrg); len(got) != 1 || got["taken@x.io"] != "viewer" {
		t.Fatalf("stored = %v, want only the seeded viewer", got)
	}
}

// Fails if PUT replaces the row instead of changing its role: the id,
// created_at, the address and the acceptance must stay, for a member who
// accepted and for one who did not, and the answer must be what GET serves.
func TestMemberPutChangesTheRoleAndKeepsTheRow(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%v", accepted), func(t *testing.T) {
			s := newClusterFake(t)
			id := s.SeedMember(testOrg, "A@x.io", "viewer")
			if accepted {
				s.AcceptMember(testOrg, id)
			}
			_, b := call(t, s, http.MethodGet, membersPath+"/"+id, "")
			want := decode(t, b)
			for _, role := range []string{"member", "admin", "admin", "viewer"} { // the same role twice changes nothing
				want["role"] = role
				code, got := putMember(t, s, id, `{"role":"`+role+`"}`)
				if code != http.StatusOK || fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("PUT %s = %d %v, want 200 %v", role, code, got, want)
				}
				_, b := call(t, s, http.MethodGet, membersPath+"/"+id, "")
				if got := decode(t, b); fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("GET after PUT %s = %v, want %v", role, got, want)
				}
			}
			if got := s.MemberRoles(testOrg); len(got) != 1 {
				t.Fatalf("members = %v, want the one row", got)
			}
		})
	}
}

// Fails if any refusal of PUT drifts in status, code or message, or changes the
// stored role. Making an owner is refused; an owner who stays one is not.
func TestMemberPutRefusals(t *testing.T) {
	s := newClusterFake(t)
	viewer := s.SeedMember(testOrg, "v@x.io", "viewer")
	owner := s.SeedMember(testOrg, "o@x.io", "owner")
	const other = "33333333-3333-4333-8333-333333333333"
	s.AddOrg(other, "Other", "other")
	foreign := s.SeedMember(other, "z@x.io", "viewer")
	for _, c := range []struct {
		name, id, body string
		status         int
		code, msg      string
	}{
		{"to owner", viewer, `{"role":"owner"}`, http.StatusForbidden, "token_not_permitted", ownerGrant},
		{"invalid role", viewer, `{"role":"root"}`, http.StatusBadRequest, "bad_request", "Role must be one of: owner, admin, member, viewer"},
		{"upper-case role", viewer, `{"role":"Admin"}`, http.StatusBadRequest, "bad_request", "Role must be one of: owner, admin, member, viewer"},
		{"no body", viewer, ``, http.StatusBadRequest, "bad_request", "Invalid JSON body"},
		{"an email", viewer, `{"role":"admin","email":"w@x.io"}`, http.StatusBadRequest, "bad_request", "Invalid JSON body"},
		{"unknown member", "00000000-0000-4000-8000-000000000000", `{"role":"admin"}`, http.StatusNotFound, "not_found", "Member not found"},
		{"another org's member", foreign, `{"role":"admin"}`, http.StatusNotFound, "not_found", "Member not found"},
		{"the last owner", owner, `{"role":"admin"}`, http.StatusConflict, "last_owner", lastOwner},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, m := putMember(t, s, c.id, c.body)
			if code != c.status || errCode(m) != c.code || messageOf(m) != c.msg {
				t.Fatalf("PUT = %d %v, want %d %s %q", code, m, c.status, c.code, c.msg)
			}
		})
	}
	if got := s.MemberRoles(testOrg); got["v@x.io"] != "viewer" || got["o@x.io"] != "owner" {
		t.Fatalf("stored = %v: a refused PUT must not modify anything", got)
	}
	if got := s.MemberRoles(other); got["z@x.io"] != "viewer" {
		t.Fatalf("the other org stores %v: a refused PUT must not modify anything", got)
	}
	if code, m := putMember(t, s, owner, `{"role":"owner"}`); code != http.StatusOK || m["role"] != "owner" {
		t.Fatalf("PUT owner on an owner = %d %v, want 200 and no change", code, m)
	}
}

// Fails if demoting or removing an owner does not follow the API's rule on who
// counts as another owner: one who accepted always does, one who has not only
// when the target has not either.
func TestMemberLastOwnerRuleCountsOnlyOwnersWhoCanSignIn(t *testing.T) {
	for _, c := range []struct {
		name                  string
		targetAccepted        bool
		other                 string // the other member's role
		otherAccepted, refuse bool
	}{
		{"another owner who accepted", true, "owner", true, false},
		{"another owner who did not accept", true, "owner", false, true},
		{"neither accepted", false, "owner", false, false},
		{"an admin who accepted is no owner", true, "admin", true, true},
	} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			t.Run(c.name+"/"+method, func(t *testing.T) {
				s := newClusterFake(t)
				s.SetLastOwnerEnforced(testOrg)
				target := s.SeedMember(testOrg, "o@x.io", "owner")
				if c.targetAccepted {
					s.AcceptMember(testOrg, target)
				}
				if id := s.SeedMember(testOrg, "other@x.io", c.other); c.otherAccepted {
					s.AcceptMember(testOrg, id)
				}
				body, done := "", http.StatusNoContent
				if method == http.MethodPut {
					body, done = `{"role":"viewer"}`, http.StatusOK
				}
				resp, b := call(t, s, method, membersPath+"/"+target, body)
				if !c.refuse {
					if resp.StatusCode != done || s.MemberRoles(testOrg)["o@x.io"] == "owner" {
						t.Fatalf("%s = %d %s, members %v: want it done", method, resp.StatusCode, b, s.MemberRoles(testOrg))
					}
					return
				}
				if m := decode(t, b); resp.StatusCode != http.StatusConflict || errCode(m) != "last_owner" || messageOf(m) != lastOwner {
					t.Fatalf("%s = %d %s, want 409 last_owner", method, resp.StatusCode, b)
				}
				if got := s.MemberRoles(testOrg)["o@x.io"]; got != "owner" {
					t.Fatalf("the refused owner is stored as %q", got)
				}
			})
		}
	}
}

// Fails if AcceptMember does not end the wait (pending false, accepted_at an
// hour after created_at), if it is recorded as a request, or if it claims
// success for a missing member.
func TestAcceptMemberEndsTheWaitOutOfBand(t *testing.T) {
	s := newClusterFake(t)
	id := s.SeedMember(testOrg, "a@x.io", "viewer")
	get := func() map[string]any {
		_, b := call(t, s, http.MethodGet, membersPath+"/"+id, "")
		return decode(t, b)
	}
	if m := get(); m["pending"] != true || m["accepted_at"] != nil {
		t.Fatalf("before accepting = %v, want pending and no accepted_at", m)
	}
	if !s.AcceptMember(testOrg, id) {
		t.Fatal("AcceptMember reported a missing member")
	}
	m := get()
	created, err := time.Parse(time.RFC3339, m["created_at"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if want := created.Add(time.Hour).Format(time.RFC3339); m["pending"] != false || m["accepted_at"] != want {
		t.Fatalf("after accepting = %v, want pending false and accepted_at %s", m, want)
	}
	if s.AcceptMember(testOrg, "00000000-0000-4000-8000-000000000000") {
		t.Fatal("AcceptMember claimed success for a missing member")
	}
	if n := len(s.Requests()); n != 2 {
		t.Fatalf("%d requests recorded, want only the two GETs", n)
	}
}

// Fails if GET of a missing member is not 404, or if DELETE is not 204 then 404.
func TestMemberGetAndDeleteLifecycle(t *testing.T) {
	s := newClusterFake(t)
	_, m := postMember(t, s, `{"email":"a@x.io","role":"viewer"}`)
	p := membersPath + "/" + m["id"].(string)
	if resp, b := call(t, s, http.MethodGet, p, ""); resp.StatusCode != http.StatusOK || decode(t, b)["email"] != "a@x.io" {
		t.Fatalf("GET = %d %s", resp.StatusCode, b)
	}
	if resp, b := call(t, s, http.MethodDelete, p, ""); resp.StatusCode != http.StatusNoContent || len(b) != 0 {
		t.Fatalf("DELETE = %d %q, want 204 empty", resp.StatusCode, b)
	}
	if resp, _ := call(t, s, http.MethodDelete, p, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second DELETE = %d, want 404", resp.StatusCode)
	}
	if resp, _ := call(t, s, http.MethodGet, p, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET after DELETE = %d, want 404", resp.StatusCode)
	}
	// the freed email can be added again
	if resp, _ := postMember(t, s, `{"email":"a@x.io","role":"viewer"}`); resp.StatusCode != http.StatusCreated {
		t.Fatalf("re-POST = %d, want 201", resp.StatusCode)
	}
}

// Fails if the fake refuses to delete the LAST owner by default: unless
// SetLastOwnerEnforced is called it models an API that does not refuse, so
// the provider's own guard is what the resource tests exercise.
func TestMemberDeleteHasNoLastOwnerGuard(t *testing.T) {
	s := newClusterFake(t)
	id := s.SeedMember(testOrg, "o@x.io", "owner")
	if resp, _ := call(t, s, http.MethodDelete, membersPath+"/"+id, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deleting the only owner = %d, want 204", resp.StatusCode)
	}
}

// Fails if another org's member is visible through this org's path.
func TestMemberOfAnotherOrgIs404(t *testing.T) {
	s := newClusterFake(t)
	const other = "33333333-3333-4333-8333-333333333333"
	s.AddOrg(other, "Other", "other")
	id := s.SeedMember(other, "z@x.io", "viewer")
	if resp, _ := call(t, s, http.MethodGet, membersPath+"/"+id, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-org GET = %d, want 404", resp.StatusCode)
	}
	if resp, _ := call(t, s, http.MethodDelete, membersPath+"/"+id, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cross-org DELETE = %d, want 404", resp.StatusCode)
	}
}

// Fails if the list ignores limit, omits next_cursor on a full page, keeps
// paging past the end, repeats/skips a member across pages, or does not clamp.
func TestMemberListPaginatesByIDWithNextCursorOnAFullPage(t *testing.T) {
	s := newClusterFake(t)
	want := map[string]bool{}
	for i := 0; i < 5; i++ {
		want[s.SeedMember(testOrg, fmt.Sprintf("u%d@x.io", i), "owner")] = true
	}
	seen := map[string]bool{}
	cursor, pages := "", 0
	for {
		path := membersPath + "?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		resp, b := call(t, s, http.MethodGet, path, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list = %d %s", resp.StatusCode, b)
		}
		m := decode(t, b)
		items := m["items"].([]any)
		if len(items) > 2 {
			t.Fatalf("page has %d items with limit=2", len(items))
		}
		for _, it := range items {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("member %s repeated across pages", id)
			}
			seen[id] = true
		}
		pages++
		nc, has := m["next_cursor"]
		if len(items) == 2 != has {
			t.Fatalf("page %d: %d items, next_cursor present=%v: must be set exactly when the page is full", pages, len(items), has)
		}
		if !has {
			break
		}
		cursor = nc.(string)
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("saw %d members over %d pages, want all 5 over 3 (2+2+1)", len(seen), pages)
	}
	// A page that is exactly full still carries the cursor (the following page is empty).
	_, b := call(t, s, http.MethodGet, membersPath+"?limit=5", "")
	if _, has := decode(t, b)["next_cursor"]; !has {
		t.Fatalf("exactly-full page lacks next_cursor: %s", b)
	}
	// limit clamps: 0 -> 1, 1000 -> 100; junk/absent -> 50
	_, b = call(t, s, http.MethodGet, membersPath+"?limit=0", "")
	if n := len(decode(t, b)["items"].([]any)); n != 1 {
		t.Fatalf("limit=0 returned %d items, want clamp to 1", n)
	}
	_, b = call(t, s, http.MethodGet, membersPath, "")
	if _, has := decode(t, b)["next_cursor"]; has {
		t.Fatalf("5 members under the default limit must not carry next_cursor")
	}
}

// Fails if SeedMemberWithID does not control list order (the resource-level
// pagination test depends on the seeded owner sorting last), or if a seeded
// row is not served by GET.
func TestSeedMemberWithIDControlsListPosition(t *testing.T) {
	s := newClusterFake(t)
	const last = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	s.SeedMemberWithID(testOrg, last, "last@x.io", "owner")
	for i := 0; i < 3; i++ {
		s.SeedMember(testOrg, fmt.Sprintf("u%d@x.io", i), "viewer")
	}
	_, b := call(t, s, http.MethodGet, membersPath+"?limit=3", "")
	m := decode(t, b)
	for _, it := range m["items"].([]any) {
		if it.(map[string]any)["id"] == last {
			t.Fatalf("id %s (max) appeared on the first page of 3 of 4: %s", last, b)
		}
	}
	if resp, gb := call(t, s, http.MethodGet, membersPath+"/"+last, ""); resp.StatusCode != http.StatusOK || decode(t, gb)["role"] != "owner" {
		t.Fatalf("GET seeded = %d %s", resp.StatusCode, gb)
	}
}

// SetRepeatingMemberCursor (ruling T14-15 support): the forced cursor is
// served as next_cursor even on an INCOMPLETE page (one member, limit=100),
// where the normal rule would omit next_cursor entirely - the "always
// answers the same next_cursor" fake behaviour a provider-level test uses to
// prove the members data source's collectAll pager fails loud on a repeated
// cursor.
func TestMemberListRepeatingCursorOverridesFullPageRule(t *testing.T) {
	s := newClusterFake(t)
	const forced = "11111111-1111-4111-8111-111111111111"
	s.SeedMember(testOrg, "solo@x.io", "viewer")
	s.SetRepeatingMemberCursor(testOrg, forced)
	_, b := call(t, s, http.MethodGet, membersPath+"?limit=100", "")
	m := decode(t, b)
	if m["next_cursor"] != forced {
		t.Fatalf("next_cursor = %v, want the forced %q even though the one-member page is far from full", m["next_cursor"], forced)
	}
}

// Fails if DELETE looks the member up and removes it under separate lock
// sections: two concurrent DELETEs of one member must give exactly one 204
// and one 404 (the real API removes with a single statement). Run repeatedly
// so a split lock is caught; the assertion is deterministic for a correct fake.
func TestMemberConcurrentDeletesYieldExactlyOne204AndOne404(t *testing.T) {
	const racers = 8
	s := newClusterFake(t)
	for round := 0; round < 300; round++ {
		id := s.SeedMember(testOrg, fmt.Sprintf("r%d@x.io", round), "viewer")
		codes := make(chan int, racers)
		start := make(chan struct{})
		for g := 0; g < racers; g++ {
			go func() {
				<-start
				req, _ := http.NewRequest(http.MethodDelete, s.URL()+"/api/v1"+membersPath+"/"+id, nil)
				req.Header.Set("Authorization", "Bearer "+s.Token())
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					codes <- -1
					return
				}
				resp.Body.Close()
				codes <- resp.StatusCode
			}()
		}
		close(start)
		got := map[int]int{}
		for g := 0; g < racers; g++ {
			got[<-codes]++
		}
		if got[http.StatusNoContent] != 1 || got[http.StatusNotFound] != racers-1 {
			t.Fatalf("round %d: %d concurrent DELETEs of one member gave %v, want exactly one 204 and %d 404", round, racers, got, racers-1)
		}
	}
}

// Fails if SetMemberRole does not change what GET and the list report, or
// if it claims success for a missing member.
func TestSetMemberRoleChangesTheStoredRoleOutOfBand(t *testing.T) {
	s := newClusterFake(t)
	id := s.SeedMember(testOrg, "a@x.io", "member")
	if !s.SetMemberRole(testOrg, id, "owner") {
		t.Fatal("SetMemberRole reported a missing member")
	}
	if _, b := call(t, s, http.MethodGet, membersPath+"/"+id, ""); decode(t, b)["role"] != "owner" {
		t.Fatalf("GET after SetMemberRole = %s", b)
	}
	if s.SetMemberRole(testOrg, "00000000-0000-4000-8000-000000000000", "owner") {
		t.Fatal("SetMemberRole claimed success for a missing member")
	}
	if n := len(s.Requests()); n != 1 {
		t.Fatalf("SetMemberRole recorded requests: %d total, want only the one GET", n)
	}
}

// Fails if SetLastOwnerEnforced does not refuse removing the only owner with
// the API's 409 last_owner (keeping the row), or if it also refuses deletes it
// does not own: an owner while another owner exists, or a non-owner.
func TestMemberDeleteOfTheLastOwnerIs409WhenEnforced(t *testing.T) {
	s := newClusterFake(t)
	s.SetLastOwnerEnforced(testOrg)
	only := s.SeedMember(testOrg, "o@x.io", "owner")
	viewer := s.SeedMember(testOrg, "v@x.io", "viewer")
	resp, b := call(t, s, http.MethodDelete, membersPath+"/"+only, "")
	m := decode(t, b)
	if resp.StatusCode != http.StatusConflict || errCode(m) != "last_owner" ||
		messageOf(m) != lastOwner {
		t.Fatalf("deleting the only owner = %d %s, want 409 last_owner with the API's message", resp.StatusCode, b)
	}
	if got := s.MemberRoles(testOrg)["o@x.io"]; got != "owner" {
		t.Fatalf("refused owner's role = %q, want the row kept as owner", got)
	}
	if resp, _ := call(t, s, http.MethodDelete, membersPath+"/"+viewer, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deleting a non-owner = %d, want 204", resp.StatusCode)
	}
	s.SeedMember(testOrg, "o2@x.io", "owner")
	if resp, _ := call(t, s, http.MethodDelete, membersPath+"/"+only, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deleting an owner while another owner exists = %d, want 204", resp.StatusCode)
	}
	// Scoped to the org it was set for.
	const other = "33333333-3333-4333-8333-333333333333"
	s.AddOrg(other, "Other", "other")
	id := s.SeedMember(other, "z@x.io", "owner")
	if resp, _ := call(t, s, http.MethodDelete, "/organizations/"+other+"/members/"+id, ""); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("deleting the only owner of an org without enforcement = %d, want 204", resp.StatusCode)
	}
}

// Fails if RefuseWritesForInsufficientRole lets a write through (or changes
// anything), answers with another status/code/message, stops recording the
// request, or also refuses reads.
func TestRefuseWritesForInsufficientRoleRefusesEveryWriteAndNoRead(t *testing.T) {
	s := newClusterFake(t)
	id := s.SeedMember(testOrg, "a@x.io", "viewer")
	s.RefuseWritesForInsufficientRole()
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, membersPath, `{"email":"b@x.io","role":"viewer"}`},
		{http.MethodDelete, membersPath + "/" + id, ""},
		{http.MethodPut, orgPath, `{"name":"Renamed"}`},
	} {
		resp, b := call(t, s, c.method, c.path, c.body)
		m := decode(t, b)
		if resp.StatusCode != http.StatusForbidden || errCode(m) != "insufficient_role" ||
			m["error"].(map[string]any)["message"] != "Your role in this organization does not permit this action" {
			t.Fatalf("%s %s = %d %s, want 403 insufficient_role with the API's message", c.method, c.path, resp.StatusCode, b)
		}
	}
	if got := s.MemberRoles(testOrg); len(got) != 1 || got["a@x.io"] != "viewer" {
		t.Fatalf("members = %v: a refused write changed something", got)
	}
	if resp, b := call(t, s, http.MethodGet, membersPath+"/"+id, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d %s, want reads unaffected", resp.StatusCode, b)
	}
	if n := len(s.Requests()); n != 4 {
		t.Fatalf("recorded %d requests, want all 4 (refused writes are still recorded)", n)
	}
}
