package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Dashboards (C15): a named, saved list of charts with a default range,
// owned by its creator, optionally public (readable by guests, C10, C12).

const dashSchema = `
CREATE TABLE IF NOT EXISTS dashboards (
	id      INTEGER PRIMARY KEY,
	name    TEXT NOT NULL,
	owner   INTEGER,                 -- users.id; NULL only while no admin account exists (adoptOrphans)
	public  INTEGER NOT NULL DEFAULT 0,
	spec    TEXT NOT NULL,           -- JSON: {"range_ms": .., "charts": [..]}
	updated INTEGER NOT NULL         -- unix ms
);
`

type Chart struct {
	Title  string   `json:"title"`
	Topics []string `json:"topics"` // topic names or MQTT filters (a topic group is "a/b/+")
	// Widget kind (F6): "" or "line", "stat", "gauge", "bar", "table",
	// "status". A widget reads either Topics or one device's records.
	Type    string   `json:"type,omitempty"`
	Device  int64    `json:"device,omitempty"`  // devices.id
	Measure string   `json:"measure,omitempty"` // "" with agg count
	Agg     string   `json:"agg,omitempty"`     // count, sum, avg, min, max; stat tiles also "last"
	Group   string   `json:"group,omitempty"`   // label to split by (bar; line with a device)
	Min     *float64 `json:"min,omitempty"`     // gauge scale
	Max     *float64 `json:"max,omitempty"`
	// A "devices" widget lists the devices this filter picks (G3).
	DeviceFilter
	// Resolved lists the stored topics the chart shows: its names, and every
	// known topic its filters match. Filled in responses only, never stored.
	Resolved []string `json:"resolved,omitempty"`
}

// resolve fills each chart's Resolved list from the known topics.
func (s *Store) resolve(d *Dashboard) {
	known := s.Topics()
	for i := range d.Charts {
		c := &d.Charts[i]
		seen := map[string]bool{}
		c.Resolved = []string{}
		for _, f := range c.Topics {
			if !strings.ContainsAny(f, "+#") {
				if !seen[f] {
					seen[f] = true
					c.Resolved = append(c.Resolved, f)
				}
				continue
			}
			for _, t := range known {
				if topicMatches(f, t.Name) && !seen[t.Name] {
					seen[t.Name] = true
					c.Resolved = append(c.Resolved, t.Name)
				}
			}
		}
	}
}

type Dashboard struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Owner   string  `json:"owner,omitempty"`
	OwnerID int64   `json:"-"`
	Public  bool    `json:"public"`
	RangeMS int64   `json:"range_ms"`
	Charts  []Chart `json:"charts"`
	Updated int64   `json:"updated"`
}

type dashSpec struct {
	RangeMS int64   `json:"range_ms"`
	Charts  []Chart `json:"charts"`
}

var errNoDashboard = errors.New("no such dashboard")

// adoptSQL gives every ownerless dashboard (made with auth off, or whose
// owner was removed) to the oldest admin account. With no admin yet they
// stay ownerless until one exists.
const adoptSQL = `UPDATE dashboards SET owner = (SELECT id FROM users WHERE role='admin' ORDER BY id LIMIT 1) WHERE owner IS NULL`

func (s *Store) adoptOrphans() error {
	_, err := s.w.Exec(adoptSQL)
	return err
}

// badInput marks a validation error, answered with 400.
type badInput struct{ error }

func badf(format string, args ...any) error { return badInput{fmt.Errorf(format, args...)} }

func validFilter(f string) bool {
	if f == "" || len(f) > 256 {
		return false
	}
	parts := strings.Split(f, "/")
	for i, p := range parts {
		if p == "#" && i != len(parts)-1 {
			return false
		}
		if p != "#" && p != "+" && strings.ContainsAny(p, "#+") {
			return false
		}
	}
	return true
}

func (d *Dashboard) validate() error {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || len(d.Name) > 100 {
		return badf("name must be 1-100 characters")
	}
	if d.RangeMS == 0 {
		d.RangeMS = hourMS
	}
	if d.RangeMS < minuteMS || d.RangeMS > 3660*24*hourMS {
		return badf("range_ms must be between one minute and ten years")
	}
	if len(d.Charts) > 50 {
		return badf("at most 50 charts")
	}
	if d.Charts == nil {
		d.Charts = []Chart{}
	}
	for i := range d.Charts {
		if err := d.Charts[i].validate(); err != nil {
			return badf("chart %d: %v", i, err)
		}
	}
	return nil
}

const dashSelect = `SELECT d.id, d.name, COALESCE(d.owner, 0), COALESCE(u.name, ''), d.public, d.spec, d.updated
	FROM dashboards d LEFT JOIN users u ON u.id = d.owner`

func scanDash(sc interface{ Scan(...any) error }) (Dashboard, error) {
	var d Dashboard
	var spec string
	var pub int
	if err := sc.Scan(&d.ID, &d.Name, &d.OwnerID, &d.Owner, &pub, &spec, &d.Updated); err != nil {
		return d, err
	}
	d.Public = pub != 0
	var sp dashSpec
	if err := json.Unmarshal([]byte(spec), &sp); err != nil {
		return d, fmt.Errorf("dashboard %d: %w", d.ID, err)
	}
	d.RangeMS, d.Charts = sp.RangeMS, sp.Charts
	return d, nil
}

// Dashboards lists the dashboards id may see: admins all, users their own
// and public ones, guests public ones (C12).
func (s *Store) Dashboards(id Ident) ([]Dashboard, error) {
	q, args := dashSelect+` WHERE d.public=1 OR ?`, []any{id.Role == roleAdmin}
	if id.Role == roleUser {
		q += ` OR d.owner=?`
		args = append(args, id.ID)
	}
	rows, err := s.r.Query(q+` ORDER BY d.name, d.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Dashboard{}
	for rows.Next() {
		d, err := scanDash(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Dashboard(dashID int64) (Dashboard, error) {
	d, err := scanDash(s.r.QueryRow(dashSelect+` WHERE d.id=?`, dashID))
	if errors.Is(err, sql.ErrNoRows) {
		return d, errNoDashboard
	}
	return d, err
}

func canSeeDash(id Ident, d Dashboard) bool {
	return d.Public || id.Role == roleAdmin || (id.Role == roleUser && d.OwnerID == id.ID)
}

func canEditDash(id Ident, d Dashboard) bool {
	return id.Role == roleAdmin || (id.Role == roleUser && d.OwnerID == id.ID)
}

func specJSON(d Dashboard) string {
	charts := make([]Chart, len(d.Charts))
	for i, c := range d.Charts {
		c.Resolved = nil
		charts[i] = c
	}
	b, _ := json.Marshal(dashSpec{d.RangeMS, charts})
	return string(b)
}

func (s *Store) CreateDashboard(d *Dashboard, owner Ident) error {
	if err := d.validate(); err != nil {
		return err
	}
	var ownerID any
	if owner.ID != 0 {
		ownerID = owner.ID
	}
	d.Updated = time.Now().UnixMilli()
	res, err := s.w.Exec(`INSERT INTO dashboards(name, owner, public, spec, updated) VALUES (?,?,?,?,?)`,
		d.Name, ownerID, d.Public, specJSON(*d), d.Updated)
	if err != nil {
		return err
	}
	d.ID, _ = res.LastInsertId()
	if owner.ID == 0 { // auth off: the oldest admin owns it
		if err := s.adoptOrphans(); err != nil {
			return err
		}
	}
	if got, err := scanDash(s.w.QueryRow(dashSelect+` WHERE d.id=?`, d.ID)); err == nil {
		*d = got
	}
	if d.Public {
		return s.loadPublicFilters()
	}
	return nil
}

// UpdateDashboard replaces name, public, range and charts; the owner stays.
func (s *Store) UpdateDashboard(d *Dashboard) error {
	if err := d.validate(); err != nil {
		return err
	}
	d.Updated = time.Now().UnixMilli()
	res, err := s.w.Exec(`UPDATE dashboards SET name=?, public=?, spec=?, updated=? WHERE id=?`,
		d.Name, d.Public, specJSON(*d), d.Updated, d.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoDashboard
	}
	return s.loadPublicFilters()
}

func (s *Store) DeleteDashboard(dashID int64) error {
	res, err := s.w.Exec(`DELETE FROM dashboards WHERE id=?`, dashID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoDashboard
	}
	return s.loadPublicFilters()
}

// loadPublicFilters refreshes the in-memory list of topics and filters on
// public dashboards: the only data guests may read (C12).
func (s *Store) loadPublicFilters() error {
	rows, err := s.w.Query(`SELECT spec FROM dashboards WHERE public=1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var fs []string
	devs := map[int64]bool{}
	var dfs []DeviceFilter
	for rows.Next() {
		var spec string
		if err := rows.Scan(&spec); err != nil {
			return err
		}
		var sp dashSpec
		if json.Unmarshal([]byte(spec), &sp) != nil {
			continue
		}
		for _, c := range sp.Charts {
			fs = append(fs, c.Topics...)
			if c.Device != 0 {
				devs[c.Device] = true
			}
			if c.Type == "devices" {
				dfs = append(dfs, c.DeviceFilter)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.public = fs
	s.publicDevices = devs
	s.publicDevFilters = dfs
	s.mu.Unlock()
	return nil
}

// PublicAllowed reports whether topic appears on a public dashboard.
func (s *Store) PublicAllowed(topic string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, f := range s.public {
		if topicMatches(f, topic) {
			return true
		}
	}
	return false
}

// PublicDevice reports whether a device has a widget on a public dashboard,
// or is one a device-list widget there can show (G3); guests see only those.
func (s *Store) PublicDevice(d *Device) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.publicDevices[d.ID] {
		return true
	}
	for _, f := range s.publicDevFilters {
		if f.MatchPlace(d) {
			return true
		}
	}
	return false
}

var widgetTypes = map[string]bool{"line": true, "stat": true, "gauge": true, "bar": true, "table": true, "status": true, "devices": true}

func (c *Chart) validate() error {
	if len(c.Title) > 100 {
		return fmt.Errorf("title longer than 100 characters")
	}
	if c.Type == "line" {
		c.Type = ""
	}
	if c.Type != "" && !widgetTypes[c.Type] {
		return fmt.Errorf("unknown type %q", c.Type)
	}
	if len(c.Topics) > 100 {
		return fmt.Errorf("at most 100 topics")
	}
	for _, t := range c.Topics {
		if !validFilter(t) {
			return fmt.Errorf("bad topic or filter %q", t)
		}
	}
	if c.Type == "devices" {
		if c.Device != 0 || len(c.Topics) > 0 {
			return fmt.Errorf("a devices widget takes a filter, not a device or topics")
		}
		return c.DeviceFilter.validate()
	}
	if c.DeviceFilter != (DeviceFilter{}) {
		return fmt.Errorf("only a devices widget takes status, mapping or location")
	}
	if c.Device != 0 && len(c.Topics) > 0 {
		return fmt.Errorf("give topics or a device, not both")
	}
	if c.Device == 0 {
		switch {
		case len(c.Topics) == 0:
			return fmt.Errorf("give 1-100 topics or a device")
		case c.Type == "bar" || c.Type == "table":
			return fmt.Errorf("a %s widget needs a device", c.Type)
		case c.Type != "" && len(c.Topics) != 1:
			return fmt.Errorf("a %s widget shows one topic", c.Type)
		}
		return nil
	}
	if c.Agg == "" {
		c.Agg = "avg"
		if c.Measure == "" {
			c.Agg = "count"
		}
	}
	if !validAggs[c.Agg] && !(c.Agg == "last" && (c.Type == "stat" || c.Type == "gauge")) {
		return fmt.Errorf("agg must be count, sum, avg, min or max")
	}
	if c.Agg != "count" && c.Measure == "" && c.Type != "table" && c.Type != "status" {
		return fmt.Errorf("give a measure for %s", c.Agg)
	}
	if c.Type == "bar" && c.Group == "" {
		return fmt.Errorf("a bar widget needs a label to group by")
	}
	if len(c.Measure) > 200 || len(c.Group) > 200 {
		return fmt.Errorf("measure or label name too long")
	}
	return nil
}
