package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func init() { pbkdf2Iter = 1000 } // keep tests fast; production uses the real count

// client is a tiny cookie-keeping HTTP client against a handler.
type client struct {
	t      *testing.T
	h      http.Handler
	cookie *http.Cookie
	basic  [2]string
	addr   string
}

func (c *client) do(method, path, body string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.addr != "" {
		req.RemoteAddr = c.addr
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	if c.basic[0] != "" {
		req.SetBasicAuth(c.basic[0], c.basic[1])
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == sessionCookie {
			if ck.MaxAge < 0 {
				c.cookie = nil
			} else {
				c.cookie = ck
			}
		}
	}
	return rec
}

func (c *client) want(method, path, body string, code int) *httptest.ResponseRecorder {
	c.t.Helper()
	rec := c.do(method, path, body)
	if rec.Code != code {
		c.t.Fatalf("%s %s %s -> %d %q, want %d", method, path, body, rec.Code, strings.TrimSpace(rec.Body.String()), code)
	}
	return rec
}

func TestAuthOff(t *testing.T) {
	s := openTest(t)
	c := &client{t: t, h: NewAPI(s, NewHub(), false)}
	c.want("GET", "/api/topics", "", 200)
	c.want("GET", "/healthz", "", 200)
	c.want("POST", "/api/dashboards", `{"name":"d","charts":[{"topics":["a/#"]}]}`, 201)
	c.want("GET", "/api/users", "", 404)
	c.want("POST", "/api/login", `{"user":"admin","password":"admin"}`, 404)
	var me struct {
		Auth bool
		Role string
	}
	json.Unmarshal(c.want("GET", "/api/me", "", 200).Body.Bytes(), &me)
	if me.Auth || me.Role != roleAdmin {
		t.Fatalf("/me with auth off = %+v", me)
	}
}

func TestDefaultAdmin(t *testing.T) {
	s := openTest(t)
	if def, err := s.EnsureDefaultAdmin(); err != nil || !def {
		t.Fatalf("first start: def=%v err=%v", def, err)
	}
	h := NewAPI(s, NewHub(), true)
	c := &client{t: t, h: h}
	c.want("GET", "/api/topics", "", 401) // guest
	c.want("GET", "/healthz", "", 200)
	c.want("POST", "/api/login", `{"user":"admin","password":"admin"}`, 200)
	old := c.cookie
	// Until the password is changed, nothing else is allowed (C14).
	c.want("GET", "/api/topics", "", 403)
	c.want("GET", "/api/users", "", 403)
	c.want("POST", "/api/me/password", `{"old":"admin","new":"short"}`, 400)
	c.want("POST", "/api/me/password", `{"old":"wrong","new":"long enough pw"}`, 403)
	c.want("POST", "/api/me/password", `{"old":"admin","new":"long enough pw"}`, 204)
	c.want("GET", "/api/topics", "", 200) // new session cookie
	c.want("GET", "/api/users", "", 200)
	// The session from before the change is gone.
	stale := &client{t: t, h: h, cookie: old}
	stale.want("GET", "/api/topics", "", 401)
	// Second start: no new account, default no longer in use.
	if def, err := s.EnsureDefaultAdmin(); err != nil || def {
		t.Fatalf("second start: def=%v err=%v", def, err)
	}
	if us, _ := s.ListUsers(); len(us) != 1 {
		t.Fatalf("accounts: %+v", us)
	}
	c.want("POST", "/api/logout", "", 204)
	c.want("GET", "/api/topics", "", 401)
	c.want("POST", "/api/login", `{"user":"admin","password":"admin"}`, 401)
}

func TestRoles(t *testing.T) {
	s := openTest(t)
	base := time.Now().Add(-10 * time.Minute).UnixMilli()
	write(t, s, []Reading{{base, "pub/a", 1}, {base, "pub/b", 2}, {base, "priv/x", 3}})
	if err := s.CreateUser("root", roleAdmin, "root password", false); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUser("ann", roleUser, "ann password", false); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateUser("bob", roleUser, "bob password", false); err != nil {
		t.Fatal(err)
	}
	h := NewAPI(s, NewHub(), true)
	login := func(u, p string) *client {
		c := &client{t: t, h: h}
		c.want("POST", "/api/login", `{"user":"`+u+`","password":"`+p+`"}`, 200)
		return c
	}
	admin, ann, bob := login("root", "root password"), login("ann", "ann password"), login("bob", "bob password")
	guest := &client{t: t, h: h}

	// Users see everything; guests nothing yet.
	ann.want("GET", "/api/topics", "", 200)
	ann.want("GET", "/api/history?topic=priv/x", "", 200)
	ann.want("GET", "/api/users", "", 403)
	guest.want("GET", "/api/topics", "", 401)
	guest.want("GET", "/api/history?topic=pub/a", "", 403)
	guest.want("POST", "/api/dashboards", `{"name":"g","charts":[]}`, 401)

	// Ann makes a private dashboard, then publishes it.
	var d Dashboard
	json.Unmarshal(ann.want("POST", "/api/dashboards", `{"name":"mine","charts":[{"title":"p","topics":["pub/+"]}]}`, 201).Body.Bytes(), &d)
	path := "/api/dashboards/" + itoa(d.ID)
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"topics":["a/#/b"]}]}`, 400)
	bob.want("GET", path, "", 404)
	guest.want("GET", path, "", 404)
	bob.want("PUT", path, `{"name":"x","public":true,"charts":[]}`, 404)
	ann.want("PUT", path, `{"name":"mine","public":true,"charts":[{"title":"p","topics":["pub/+"]}]}`, 200)

	// Now guests read it and only its topics; bob sees but cannot edit.
	guest.want("GET", path, "", 200)
	var list []Dashboard
	json.Unmarshal(guest.want("GET", "/api/dashboards", "", 200).Body.Bytes(), &list)
	if len(list) != 1 || list[0].Owner != "ann" {
		t.Fatalf("guest list: %+v", list)
	}
	guest.want("GET", "/api/history?topic=pub/a&topic=pub/b", "", 200)
	guest.want("GET", "/api/history?topic=pub/a&topic=priv/x", "", 403)
	guest.want("GET", "/api/topics", "", 401)
	bob.want("GET", path, "", 200)
	bob.want("PUT", path, `{"name":"x","charts":[]}`, 403)
	bob.want("DELETE", path, "", 403)

	// Admin edits anyone's dashboard and manages accounts.
	admin.want("PUT", path, `{"name":"mine","public":false,"charts":[{"topics":["pub/+"]}]}`, 200)
	guest.want("GET", "/api/history?topic=pub/a", "", 403)
	admin.want("POST", "/api/users", `{"name":"cy","role":"user","password":"temporary pw"}`, 201)
	admin.want("POST", "/api/users", `{"name":"cy","role":"user","password":"temporary pw"}`, 409)
	cy := login("cy", "temporary pw")
	cy.want("GET", "/api/topics", "", 403) // must change first
	admin.want("PUT", "/api/users/ann", `{"role":"admin"}`, 204)
	ann.want("GET", "/api/users", "", 200) // role applies to the live session
	admin.want("PUT", "/api/users/ann", `{"password":"reset password"}`, 204)
	ann.want("GET", "/api/topics", "", 401) // sessions ended by the reset
	admin.want("DELETE", "/api/users/bob", "", 204)
	bob.want("GET", "/api/topics", "", 401)
	admin.want("DELETE", "/api/users/nobody", "", 404)

	// The last admin cannot be removed or demoted.
	admin.want("DELETE", "/api/users/ann", "", 204)
	admin.want("PUT", "/api/users/root", `{"role":"user"}`, 409)
	admin.want("DELETE", "/api/users/root", "", 409)
	// The dashboard of a removed owner goes to the oldest admin.
	var after Dashboard
	json.Unmarshal(admin.want("GET", path, "", 200).Body.Bytes(), &after)
	if after.Owner != "root" {
		t.Fatalf("owner after removal: %q", after.Owner)
	}
	admin.want("DELETE", path, "", 204)

	// Mutations need JSON (keeps cross-site form posts out).
	rec := admin.do("POST", "/api/dashboards", "")
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("no JSON -> %d", rec.Code)
	}
}

func TestBasicAuthAndRateLimit(t *testing.T) {
	s := openTest(t)
	if err := s.CreateUser("bot", roleUser, "bot password", false); err != nil {
		t.Fatal(err)
	}
	h := NewAPI(s, NewHub(), true)
	ok := &client{t: t, h: h, basic: [2]string{"bot", "bot password"}, addr: "10.0.0.1:1"}
	ok.want("GET", "/api/topics", "", 200)
	ok.want("GET", "/api/topics", "", 200) // cached path
	// A password changed elsewhere (the CLI) stops the cached one at once.
	if err := s.SetPassword("bot", "other password", false); err != nil {
		t.Fatal(err)
	}
	ok.want("GET", "/api/topics", "", 401)

	bad := &client{t: t, h: h, basic: [2]string{"bot", "nope"}, addr: "10.0.0.2:1"}
	for range maxFails - 1 { // the 401 above already counted: one shared limit
		bad.want("GET", "/api/topics", "", 401)
	}
	bad.want("GET", "/api/topics", "", 429)
	bad.want("POST", "/api/login", `{"user":"bot","password":"other password"}`, 429)
	// The limit is shared by every client (C16), the right password included.
	other := &client{t: t, h: h, addr: "10.0.0.3:1"}
	other.want("POST", "/api/login", `{"user":"bot","password":"other password"}`, 429)
	other.want("GET", "/healthz", "", 200)
	// The page and guests are unaffected.
	other.want("GET", "/api/me", "", 200)
}

func TestGuestLiveFilter(t *testing.T) {
	s := openTest(t)
	if err := s.CreateDashboard(&Dashboard{Name: "p", Public: true, Charts: []Chart{{Topics: []string{"pub/#"}}}}, Ident{}); err != nil {
		t.Fatal(err)
	}
	hub := NewHub()
	c := &sseClient{ch: make(chan []Reading, 4), allow: s.PublicAllowed}
	hub.add(c)
	hub.Broadcast([]Reading{{1, "pub/a", 1}, {1, "priv/x", 2}, {1, "pub/b/c", 3}})
	got := <-c.ch
	if len(got) != 2 || got[0].Topic != "pub/a" || got[1].Topic != "pub/b/c" {
		t.Fatalf("guest got %+v", got)
	}
	hub.Broadcast([]Reading{{1, "priv/x", 2}})
	select {
	case b := <-c.ch:
		t.Fatalf("guest got private batch %+v", b)
	default:
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// TestAuthModeSwitch: MQMETRY_AUTH_MODE can be flipped between restarts in
// either direction without losing accounts, dashboards or access.
func TestAuthModeSwitch(t *testing.T) {
	s := openTest(t)
	start := func(on bool) *client {
		if on {
			if _, err := s.EnsureDefaultAdmin(); err != nil {
				t.Fatal(err)
			}
		}
		return &client{t: t, h: NewAPI(s, NewHub(), on)}
	}

	// Off, no accounts yet: a dashboard made now has no owner...
	off := start(false)
	var d0 Dashboard
	json.Unmarshal(off.want("POST", "/api/dashboards", `{"name":"made while off","charts":[{"topics":["a/#"]}]}`, 201).Body.Bytes(), &d0)
	if d0.Owner != "" {
		t.Fatalf("owner with no accounts: %q", d0.Owner)
	}

	// On, first time: the default admin appears and must change its password.
	on := start(true)
	on.want("GET", "/api/topics", "", 401)
	on.want("GET", "/api/dashboards/1", "", 404) // private
	on.want("POST", "/api/login", `{"user":"admin","password":"admin"}`, 200)
	on.want("POST", "/api/me/password", `{"old":"admin","new":"admin password"}`, 204)
	// ...until an admin exists, which then owns it.
	var d1 Dashboard
	json.Unmarshal(on.want("GET", "/api/dashboards/1", "", 200).Body.Bytes(), &d1)
	if d1.Owner != "admin" {
		t.Fatalf("owner after first admin: %q", d1.Owner)
	}
	on.want("POST", "/api/users", `{"name":"ann","role":"user","password":"temporary pw"}`, 201)
	cookie := on.cookie

	// Off again: everything open, the cookie is simply ignored.
	off = start(false)
	off.cookie = cookie
	off.want("GET", "/api/topics", "", 200)
	off.want("PUT", "/api/dashboards/1", `{"name":"edited while off","charts":[]}`, 200)
	// With an admin present, a dashboard made while off belongs to it at once.
	var d2 Dashboard
	json.Unmarshal(off.want("POST", "/api/dashboards", `{"name":"second","charts":[]}`, 201).Body.Bytes(), &d2)
	if d2.Owner != "admin" {
		t.Fatalf("owner of dashboard made while off: %q", d2.Owner)
	}

	// On again: no second default admin, accounts and sessions still work.
	on2 := start(true)
	on2.cookie = cookie
	on2.want("GET", "/api/users", "", 200)
	if us, _ := s.ListUsers(); len(us) != 2 {
		t.Fatalf("accounts after switching: %+v", us)
	}
	var d Dashboard
	json.Unmarshal(on2.want("GET", "/api/dashboards/1", "", 200).Body.Bytes(), &d)
	if d.Name != "edited while off" {
		t.Fatalf("dashboard: %+v", d)
	}
	guest := &client{t: t, h: on2.h}
	guest.want("GET", "/api/topics", "", 401)
}
