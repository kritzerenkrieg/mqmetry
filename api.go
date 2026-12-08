package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

// ---------------------------------------------------------------- SSE hub

type sseClient struct {
	ch      chan []Reading
	filters []string          // empty = every topic
	allow   func(string) bool // nil = every topic; guests: public dashboards only
}

type Hub struct {
	mu      sync.Mutex
	clients map[*sseClient]struct{}
	closed  bool
}

func NewHub() *Hub { return &Hub{clients: map[*sseClient]struct{}{}} }

// Broadcast is called by the writer after each committed batch. A client that
// cannot keep up is disconnected (its EventSource reconnects and refetches
// history) rather than slowing the writer down.
func (h *Hub) Broadcast(batch []Reading) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		sel := batch
		if len(c.filters) > 0 || c.allow != nil {
			sel = nil
			for _, r := range batch {
				if c.wants(r.Topic) {
					sel = append(sel, r)
				}
			}
			if len(sel) == 0 {
				continue
			}
		}
		select {
		case c.ch <- sel:
		default:
			delete(h.clients, c)
			close(c.ch)
		}
	}
}

func (c *sseClient) wants(topic string) bool {
	if c.allow != nil && !c.allow(topic) {
		return false
	}
	if len(c.filters) == 0 {
		return true
	}
	for _, f := range c.filters {
		if topicMatches(f, topic) {
			return true
		}
	}
	return false
}

func (h *Hub) add(c *sseClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.clients[c] = struct{}{}
	return true
}

func (h *Hub) remove(c *sseClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.ch)
	}
}

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for c := range h.clients {
		delete(h.clients, c)
		close(c.ch)
	}
}

// ---------------------------------------------------------------- handlers

type api struct {
	s      *Store
	hub    *Hub
	authOn bool
	auth   *Authenticator
}

const sessionCookie = "mqmetry_session"

// NewAPI builds the HTTP handler. With authOn false every request is
// treated as an admin and the account routes are absent (C5, C10).
// /healthz and the static page are always open.
func NewAPI(s *Store, hub *Hub, authOn bool) http.Handler {
	a := &api{s: s, hub: hub, authOn: authOn, auth: NewAuthenticator(s)}
	mux := http.NewServeMux() // API routes only (C4)
	mux.HandleFunc("GET /api/me", a.me)
	mux.HandleFunc("GET /api/topics", a.need(roleUser, a.topics))
	mux.HandleFunc("GET /api/history", a.need(roleGuest, a.history))
	mux.HandleFunc("GET /api/stats", a.need(roleGuest, a.stats))
	mux.HandleFunc("GET /api/live", a.need(roleGuest, a.live))

	mux.HandleFunc("GET /api/dashboards", a.need(roleGuest, a.listDashboards))
	mux.HandleFunc("GET /api/dashboards/{id}", a.need(roleGuest, a.getDashboard))
	mux.HandleFunc("POST /api/dashboards", a.need(roleUser, a.createDashboard))
	mux.HandleFunc("PUT /api/dashboards/{id}", a.need(roleUser, a.updateDashboard))
	mux.HandleFunc("DELETE /api/dashboards/{id}", a.need(roleUser, a.deleteDashboard))
	registerDeviceRoutes(mux, a)

	if authOn {
		mux.HandleFunc("POST /api/login", a.login)
		mux.HandleFunc("POST /api/logout", a.logout)
		mux.HandleFunc("POST /api/me/password", a.need(roleUser, a.changePassword))
		mux.HandleFunc("GET /api/users", a.need(roleAdmin, a.listUsers))
		mux.HandleFunc("POST /api/users", a.need(roleAdmin, a.createUser))
		mux.HandleFunc("PUT /api/users/{name}", a.need(roleAdmin, a.updateUser))
		mux.HandleFunc("DELETE /api/users/{name}", a.need(roleAdmin, a.deleteUser))
	}

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	sub, _ := fs.Sub(webFS, "web")
	root.Handle("GET /", http.FileServerFS(sub))
	apiH := jsonRouteErrors(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			apiH.ServeHTTP(w, r)
			return
		}
		root.ServeHTTP(w, r)
	})
}

// jsonRouteErrors answers unknown API paths (404) and wrong methods (405,
// with Allow) in JSON instead of the mux's plain text.
func jsonRouteErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			probe := &statusProbe{h: http.Header{}}
			mux.ServeHTTP(probe, r)
			if allow := probe.h.Get("Allow"); allow != "" {
				w.Header().Set("Allow", allow)
			}
			msg := http.StatusText(probe.code)
			if probe.code == http.StatusNotFound {
				msg = "no such API route: " + r.URL.Path
			}
			jsonError(w, msg, probe.code)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// statusProbe records only the status and headers a handler writes.
type statusProbe struct {
	h    http.Header
	code int
}

func (p *statusProbe) Header() http.Header         { return p.h }
func (p *statusProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *statusProbe) WriteHeader(c int)           { p.code = c }

// jsonError writes {"error": msg} with the status code (C4).
func jsonError(w http.ResponseWriter, msg string, code int) {
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

type ctxKey struct{}

func identOf(r *http.Request) Ident {
	id, _ := r.Context().Value(ctxKey{}).(Ident)
	return id
}

// resolve finds who sent r: a session cookie, else basic auth (for scripts),
// else a guest. ok is false, with the response written, when basic auth
// credentials were sent and are wrong or rate-limited.
func (a *api) resolve(w http.ResponseWriter, r *http.Request) (Ident, bool) {
	if !a.authOn {
		return Ident{Role: roleAdmin}, true
	}
	now := time.Now()
	if c, err := r.Cookie(sessionCookie); err == nil {
		if id, ok := a.s.SessionIdent(c.Value, now); ok {
			return id, true
		}
	}
	if user, pass, ok := r.BasicAuth(); ok {
		if a.auth.Limited(now) {
			jsonError(w, "too many failed logins, wait a minute", http.StatusTooManyRequests)
			return Ident{}, false
		}
		id, err := a.auth.Check(user, pass, now)
		if err != nil {
			if !errors.Is(err, errBadLogin) {
				log.Printf("auth: %v", err)
			}
			jsonError(w, "unauthorized", http.StatusUnauthorized)
			return Ident{}, false
		}
		return id, true
	}
	return Ident{Role: roleGuest}, true
}

// need wraps h so it runs only for min's role or higher (C12). A user who
// still has to change their password may only do that (C14).
func (a *api) need(min string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := a.resolve(w, r)
		if !ok {
			return
		}
		if id.MustChange && r.URL.Path != "/api/me/password" {
			jsonError(w, "password change required", http.StatusForbidden)
			return
		}
		if roleRank(id.Role) < roleRank(min) {
			if id.Role == roleGuest {
				jsonError(w, "login required", http.StatusUnauthorized)
			} else {
				jsonError(w, "forbidden", http.StatusForbidden)
			}
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, id)))
	}
}

func (a *api) me(w http.ResponseWriter, r *http.Request) {
	id, ok := a.resolve(w, r)
	if !ok {
		return
	}
	writeJSON(w, struct {
		Auth bool `json:"auth"`
		Ident
	}{a.authOn, id})
}

// readJSON decodes a JSON body. Requiring application/json also keeps
// plain cross-site form posts out (they cannot set it without CORS).
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(ct) != "application/json" {
		jsonError(w, "send application/json", http.StatusUnsupportedMediaType)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		jsonError(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func (a *api) setSession(w http.ResponseWriter, r *http.Request, userID int64) bool {
	token, exp, err := a.s.NewSession(userID, time.Now())
	if err != nil {
		log.Printf("session: %v", err)
		jsonError(w, "session failed", http.StatusInternalServerError)
		return false
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", Expires: exp,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
	return true
}

// POST /api/login {"user": .., "password": ..}
func (a *api) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	now := time.Now()
	if a.auth.Limited(now) {
		jsonError(w, "too many failed logins, wait a minute", http.StatusTooManyRequests)
		return
	}
	id, err := a.auth.Check(in.User, in.Password, now)
	if err != nil {
		if !errors.Is(err, errBadLogin) {
			log.Printf("login: %v", err)
		}
		jsonError(w, errBadLogin.Error(), http.StatusUnauthorized)
		return
	}
	if a.setSession(w, r, id.ID) {
		writeJSON(w, id)
	}
}

func (a *api) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := a.s.DeleteSession(c.Value); err != nil {
			log.Printf("logout: %v", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/me/password {"old": .., "new": ..}. Ends every session of the user,
// then logs this browser back in with a new one.
func (a *api) changePassword(w http.ResponseWriter, r *http.Request) {
	id := identOf(r)
	var in struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	u, err := a.s.userByName(id.Name)
	if err != nil {
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	switch {
	case !u.check(in.Old):
		jsonError(w, errWrongOldPwd.Error(), http.StatusForbidden)
		return
	case in.New == in.Old:
		jsonError(w, errSamePass.Error(), http.StatusBadRequest)
		return
	}
	if err := a.s.SetPassword(id.Name, in.New, false); err != nil {
		jsonError(w, err.Error(), statusFor(err))
		return
	}
	if _, err := r.Cookie(sessionCookie); err == nil {
		a.setSession(w, r, id.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func statusFor(err error) int {
	switch {
	case errors.Is(err, errNoUser), errors.Is(err, errNoDashboard):
		return http.StatusNotFound
	case errors.Is(err, errUserExists), errors.Is(err, errLastAdmin):
		return http.StatusConflict
	case errors.Is(err, errBadRole), errors.Is(err, errBadName), errors.Is(err, errShortPass), errors.As(err, new(badInput)):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (a *api) fail(w http.ResponseWriter, what string, err error) {
	code := statusFor(err)
	if code == http.StatusInternalServerError {
		log.Printf("%s: %v", what, err)
		jsonError(w, what+" failed", code)
		return
	}
	jsonError(w, err.Error(), code)
}

// ---------------------------------------------------------------- users (admin)

type userOut struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	MustChange bool   `json:"must_change"`
	Created    int64  `json:"created"`
}

func (a *api) listUsers(w http.ResponseWriter, _ *http.Request) {
	us, err := a.s.ListUsers()
	if err != nil {
		a.fail(w, "list users", err)
		return
	}
	out := []userOut{}
	for _, u := range us {
		out = append(out, userOut{u.Name, u.Role, u.MustChange, u.Created})
	}
	writeJSON(w, out)
}

// POST /api/users {"name", "role", "password"}: the new user must change the
// password at first login.
func (a *api) createUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		Role     string `json:"role"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Password) < minPasswordLen {
		jsonError(w, errShortPass.Error(), http.StatusBadRequest)
		return
	}
	if err := a.s.CreateUser(in.Name, in.Role, in.Password, true); err != nil {
		a.fail(w, "create user", err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// PUT /api/users/{name} {"role"?, "password"?}: a reset password must be
// changed at next login.
func (a *api) updateUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Role     *string `json:"role"`
		Password *string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	name := r.PathValue("name")
	if in.Role != nil {
		if err := a.s.SetRole(name, *in.Role); err != nil {
			a.fail(w, "set role", err)
			return
		}
	}
	if in.Password != nil {
		if err := a.s.SetPassword(name, *in.Password, true); err != nil {
			a.fail(w, "set password", err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *api) deleteUser(w http.ResponseWriter, r *http.Request) {
	if err := a.s.DeleteUser(r.PathValue("name")); err != nil {
		a.fail(w, "delete user", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- dashboards

func (a *api) listDashboards(w http.ResponseWriter, r *http.Request) {
	ds, err := a.s.Dashboards(identOf(r))
	if err != nil {
		a.fail(w, "list dashboards", err)
		return
	}
	for i := range ds {
		a.s.resolve(&ds[i])
	}
	writeJSON(w, ds)
}

// dashFor loads the dashboard in the path if id may see it. Dashboards it
// may not see answer 404, so their existence does not leak.
func (a *api) dashFor(w http.ResponseWriter, r *http.Request) (Dashboard, bool) {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		jsonError(w, "bad id", http.StatusBadRequest)
		return Dashboard{}, false
	}
	d, err := a.s.Dashboard(n)
	if err == nil && !canSeeDash(identOf(r), d) {
		err = errNoDashboard
	}
	if err != nil {
		a.fail(w, "get dashboard", err)
		return Dashboard{}, false
	}
	return d, true
}

func (a *api) getDashboard(w http.ResponseWriter, r *http.Request) {
	if d, ok := a.dashFor(w, r); ok {
		a.s.resolve(&d)
		writeJSON(w, d)
	}
}

type dashIn struct {
	Name    string  `json:"name"`
	Public  bool    `json:"public"`
	RangeMS int64   `json:"range_ms"`
	Charts  []Chart `json:"charts"`
}

func (a *api) createDashboard(w http.ResponseWriter, r *http.Request) {
	var in dashIn
	if !readJSON(w, r, &in) {
		return
	}
	d := Dashboard{Name: in.Name, Public: in.Public, RangeMS: in.RangeMS, Charts: in.Charts}
	if err := a.s.CreateDashboard(&d, identOf(r)); err != nil {
		a.fail(w, "create dashboard", err)
		return
	}
	a.s.resolve(&d)
	writeJSONCode(w, http.StatusCreated, d)
}

// PUT /api/dashboards/{id}: replaces name, public, range_ms and charts. Only the
// owner or an admin (C12, C15).
func (a *api) updateDashboard(w http.ResponseWriter, r *http.Request) {
	d, ok := a.dashFor(w, r)
	if !ok {
		return
	}
	if !canEditDash(identOf(r), d) {
		jsonError(w, "forbidden", http.StatusForbidden)
		return
	}
	var in dashIn
	if !readJSON(w, r, &in) {
		return
	}
	d.Name, d.Public, d.RangeMS, d.Charts = in.Name, in.Public, in.RangeMS, in.Charts
	if err := a.s.UpdateDashboard(&d); err != nil {
		a.fail(w, "update dashboard", err)
		return
	}
	a.s.resolve(&d)
	writeJSON(w, d)
}

func (a *api) deleteDashboard(w http.ResponseWriter, r *http.Request) {
	d, ok := a.dashFor(w, r)
	if !ok {
		return
	}
	if !canEditDash(identOf(r), d) {
		jsonError(w, "forbidden", http.StatusForbidden)
		return
	}
	if err := a.s.DeleteDashboard(d.ID); err != nil {
		a.fail(w, "delete dashboard", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, v any) { writeJSONCode(w, http.StatusOK, v) }

func writeJSONCode(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("http: encode: %v", err)
	}
}

func (a *api) topics(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, a.s.Topics())
}

// maxAutoPoints is roughly how many buckets res=auto aims for (C9).
const maxAutoPoints = 3000

// autoRes picks the resolution for a span: raw up to 1 h (C2), then the
// finest tier giving at most about maxAutoPoints buckets, else the coarsest.
// It returns the tier index, or -1 for raw.
func autoRes(span int64, tiers []Tier) int {
	if span <= hourMS || len(tiers) == 0 {
		return -1
	}
	for i, t := range tiers {
		if span/t.Width <= maxAutoPoints {
			return i
		}
	}
	return len(tiers) - 1
}

// resolve reads the res parameter: auto, raw or a tier name.
func (a *api) resolution(res string, span int64) (int, string, bool) {
	tiers := a.s.Tiers()
	ti := -1
	switch res {
	case "", "auto":
		ti = autoRes(span, tiers)
	case "raw":
	default:
		var ok bool
		if ti, ok = a.s.TierByName(res); !ok {
			return 0, "", false
		}
	}
	if ti < 0 {
		return -1, "raw", true
	}
	return ti, tiers[ti].Name(), true
}

func (a *api) resChoices() string {
	names := []string{"auto", "raw"}
	for _, t := range a.s.Tiers() {
		names = append(names, t.Name())
	}
	return strings.Join(names, ", ")
}

// timeRange reads from/to (default: the last hour).
func timeRange(w http.ResponseWriter, q url.Values) (int64, int64, bool) {
	now := time.Now()
	to, err := timeParam(q.Get("to"), now, now.UnixMilli())
	if err != nil {
		jsonError(w, "bad to: "+err.Error(), http.StatusBadRequest)
		return 0, 0, false
	}
	from, err := timeParam(q.Get("from"), now, to-hourMS)
	if err != nil {
		jsonError(w, "bad from: "+err.Error(), http.StatusBadRequest)
		return 0, 0, false
	}
	if from >= to {
		jsonError(w, "from must be before to", http.StatusBadRequest)
		return 0, 0, false
	}
	return from, to, true
}

// topicsParam reads 1-100 topic parameters; guests may only name topics
// on public dashboards (C12).
func (a *api) topicsParam(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	topics := r.URL.Query()["topic"]
	if len(topics) == 0 || len(topics) > 100 {
		jsonError(w, "give 1-100 topic parameters", http.StatusBadRequest)
		return nil, false
	}
	if identOf(r).Role == roleGuest {
		for _, name := range topics {
			if !a.s.PublicAllowed(name) {
				jsonError(w, "topic not on a public dashboard: "+name, http.StatusForbidden)
				return nil, false
			}
		}
	}
	return topics, true
}

type series struct {
	Topic string    `json:"topic"`
	T     []int64   `json:"t"`
	V     []float64 `json:"v"`
	Min   []float64 `json:"min,omitempty"`
	Max   []float64 `json:"max,omitempty"`
}

const rawLimit = 50_000

// GET /api/history?topic=a/b&topic=c/d&from=<time>&to=<time>&res=auto|raw|<tier>
func (a *api) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	topics, ok := a.topicsParam(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, q)
	if !ok {
		return
	}
	ti, res, ok := a.resolution(q.Get("res"), to-from)
	if !ok {
		jsonError(w, "res must be one of "+a.resChoices(), http.StatusBadRequest)
		return
	}

	out := struct {
		Res    string   `json:"res"`
		From   int64    `json:"from"`
		To     int64    `json:"to"`
		Series []series `json:"series"`
	}{res, from, to, []series{}}
	for _, name := range topics {
		sr := series{Topic: name, T: []int64{}, V: []float64{}}
		if id, ok := a.s.topicID(name); ok {
			var pts []Point
			var err error
			if ti < 0 {
				pts, err = a.s.Raw(r.Context(), id, from, to, rawLimit)
			} else {
				pts, err = a.s.Bucketed(r.Context(), id, from, to, ti)
			}
			if err != nil {
				log.Printf("history %s: %v", name, err)
				jsonError(w, "query failed", http.StatusInternalServerError)
				return
			}
			for _, p := range pts {
				sr.T = append(sr.T, p.TS)
				sr.V = append(sr.V, p.Avg)
				if ti >= 0 {
					sr.Min = append(sr.Min, p.Min)
					sr.Max = append(sr.Max, p.Max)
				}
			}
		}
		out.Series = append(out.Series, sr)
	}
	writeJSON(w, out)
}

// GET /api/stats?topic=a/b&topic=c/d&from=<time>&to=<time> (C8): count,
// min, max, avg, sum, first and last over exactly [from, to), per topic.
func (a *api) stats(w http.ResponseWriter, r *http.Request) {
	topics, ok := a.topicsParam(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, r.URL.Query())
	if !ok {
		return
	}
	type topicStats struct {
		Topic string `json:"topic"`
		Stats
	}
	out := struct {
		From  int64        `json:"from"`
		To    int64        `json:"to"`
		Stats []topicStats `json:"stats"`
	}{from, to, []topicStats{}}
	for _, name := range topics {
		ts := topicStats{Topic: name}
		if id, ok := a.s.topicID(name); ok {
			st, err := a.s.RangeStats(r.Context(), id, from, to)
			if err != nil {
				log.Printf("stats %s: %v", name, err)
				jsonError(w, "query failed", http.StatusInternalServerError)
				return
			}
			ts.Stats = st
		}
		out.Stats = append(out.Stats, ts)
	}
	writeJSON(w, out)
}

// timeParam parses a from/to parameter in any form parseTimeParam takes
// (epoch s/ms/µs/ns, ISO 8601, HTTP dates, "now-1h"), or returns def.
func timeParam(v string, now time.Time, def int64) (int64, error) {
	if strings.TrimSpace(v) == "" {
		return def, nil
	}
	return parseTimeParam(v, now)
}

// GET /api/live?topic=<filter>&topic=<filter>
// Server-sent events; each event is a JSON array of [ts_ms, topic, value].
func (a *api) live(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		jsonError(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var filters []string
	for _, f := range r.URL.Query()["topic"] {
		if f = strings.TrimSpace(f); f != "" {
			filters = append(filters, f)
		}
	}
	c := &sseClient{ch: make(chan []Reading, 64), filters: filters}
	if identOf(r).Role == roleGuest {
		c.allow = a.s.PublicAllowed // checked per reading, so un-publishing applies at once
	}
	if !a.hub.add(c) {
		jsonError(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	defer a.hub.remove(c)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.Write([]byte("retry: 3000\n\n"))
	fl.Flush()

	// Reverse proxies drop idle connections; keep it warm.
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			w.Write([]byte(": ping\n\n"))
			fl.Flush()
		case batch, ok := <-c.ch:
			if !ok {
				return
			}
			rows := make([][3]any, len(batch))
			for i, rd := range batch {
				rows[i] = [3]any{rd.TS, rd.Topic, rd.Value}
			}
			b, _ := json.Marshal(rows)
			w.Write([]byte("data: "))
			w.Write(b)
			w.Write([]byte("\n\n"))
			fl.Flush()
		}
	}
}
