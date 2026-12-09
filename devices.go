package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Devices and payload mapping (phase F). A mapping says how to read the
// payloads of matching topics: where the records are, which field names the
// device, which is the time (and its zone), which fields are labels and
// which are measures (F1, F8). Each record becomes one row of the events
// table (F2); hourly aggregates per device and label serve ranges past the
// events' retention (F9).

const deviceSchema = `
DROP TABLE IF EXISTS samples; -- one message per topic; replaced by payload_samples
CREATE TABLE IF NOT EXISTS payload_samples (
	topic   TEXT NOT NULL,     -- MQTT topic
	shape   TEXT NOT NULL,     -- hash of the payload's key paths
	ts      INTEGER NOT NULL,  -- when it arrived, unix ms
	payload BLOB NOT NULL,     -- the newest payload of this shape, as received (F3)
	PRIMARY KEY (topic, shape)
);
CREATE TABLE IF NOT EXISTS mappings (
	id      INTEGER PRIMARY KEY,
	name    TEXT NOT NULL,
	filter  TEXT NOT NULL,     -- MQTT topic filter
	spec    TEXT NOT NULL,     -- JSON MapSpec
	owner   INTEGER,           -- users.id; NULL with auth off
	updated INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS devices (
	id         INTEGER PRIMARY KEY,
	mapping    INTEGER NOT NULL,  -- mappings.id
	key        TEXT NOT NULL,     -- value of the mapping's device field
	name       TEXT NOT NULL,
	first_seen INTEGER NOT NULL,
	last_seen  INTEGER NOT NULL,
	offline_after INTEGER,       -- seconds without a message before offline; NULL = the mapping's default (F5)
	location   TEXT,              -- set by hand; overrides payload_location (G1)
	payload_location TEXT,        -- latest value of the mapping's location field (G1)
	UNIQUE (mapping, key)
);
CREATE TABLE IF NOT EXISTS events (
	id       INTEGER PRIMARY KEY,
	device   INTEGER NOT NULL,  -- devices.id
	ts       INTEGER NOT NULL,  -- record time, unix ms
	labels   TEXT NOT NULL,     -- JSON object of strings
	measures TEXT NOT NULL      -- JSON object of numbers
);
CREATE INDEX IF NOT EXISTS events_device_ts ON events(device, ts);
CREATE INDEX IF NOT EXISTS events_ts ON events(ts);
CREATE TABLE IF NOT EXISTS event_agg (
	device INTEGER NOT NULL,
	ts     INTEGER NOT NULL,  -- hour start
	lk     TEXT NOT NULL,     -- label name; '' = all records
	lv     TEXT NOT NULL,     -- label value; '' with lk ''
	m      TEXT NOT NULL,     -- measure; '' = record count
	n      INTEGER NOT NULL,
	sum    REAL NOT NULL,
	min    REAL NOT NULL,
	max    REAL NOT NULL,
	PRIMARY KEY (device, ts, lk, lv, m)
) WITHOUT ROWID;
`

const (
	maxSampleBytes      = 64 << 10
	maxRecordsPerMsg    = 1000
	defaultOfflineAfter = 300 // seconds
)

// ---------------------------------------------------------------- samples (F3)

// A topic can carry several kinds of message (records, heartbeats, ...).
// The newest message of each shape is kept, a few shapes per topic, so the
// mapping dialog can show every kind (F3).

const (
	maxShapesPerTopic = 4
	maxSampleTotal    = 32 << 20 // bytes of samples kept in all
)

type sample struct {
	shape   string
	ts      int64
	payload []byte
	dirty   bool
}

type sampleBook struct {
	mu    sync.Mutex
	m     map[string][]*sample // topic -> newest first
	total int
	gone  []shapeKey // evicted shapes still to delete from the table
}

type shapeKey struct{ topic, shape string }

// shapeOf names a payload's structure: its key paths, values ignored, list
// items merged. Messages that differ only in values share a shape.
func shapeOf(p []byte) string {
	doc, ok := decodeJSON(p)
	if !ok {
		return "text"
	}
	paths := map[string]bool{}
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				walk(c, path+"."+k)
			}
			if len(x) == 0 {
				paths[path+"{}"] = true
			}
		case []any:
			for i, c := range x {
				if i >= 20 {
					break
				}
				walk(c, path+"[]")
			}
			if len(x) == 0 {
				paths[path+"[]"] = true
			}
		default:
			paths[path] = true
		}
	}
	walk(doc, "")
	keys := make([]string, 0, len(paths))
	for k := range paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return hex.EncodeToString(h[:8])
}

// RecordSample keeps the newest payload of each shape of a topic;
// Maintenance persists it.
func (s *Store) RecordSample(topic string, payload []byte, ts int64) {
	if len(payload) > maxSampleBytes {
		payload = payload[:maxSampleBytes]
	}
	shape := shapeOf(payload)
	b := &s.samples
	b.mu.Lock()
	defer b.mu.Unlock()
	list := b.m[topic]
	for i, x := range list {
		if x.shape == shape {
			b.total += len(payload) - len(x.payload)
			x.ts, x.payload, x.dirty = ts, append(x.payload[:0], payload...), true
			copy(list[1:i+1], list[:i]) // newest first
			list[0] = x
			return
		}
	}
	if b.total+len(payload) > maxSampleTotal {
		return // budget spent: known shapes still update, new ones wait
	}
	x := &sample{shape, ts, append([]byte(nil), payload...), true}
	list = append([]*sample{x}, list...)
	b.total += len(payload)
	if len(list) > maxShapesPerTopic {
		old := list[len(list)-1]
		list = list[:len(list)-1]
		b.total -= len(old.payload)
		b.gone = append(b.gone, shapeKey{topic, old.shape})
	}
	b.m[topic] = list
}

func (s *Store) loadSamples() error {
	rows, err := s.w.Query(`SELECT topic, shape, ts, payload FROM payload_samples ORDER BY topic, ts DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	b := &s.samples
	b.m, b.total = map[string][]*sample{}, 0
	for rows.Next() {
		x := &sample{}
		var t string
		if err := rows.Scan(&t, &x.shape, &x.ts, &x.payload); err != nil {
			return err
		}
		if len(b.m[t]) < maxShapesPerTopic {
			b.m[t] = append(b.m[t], x)
			b.total += len(x.payload)
		}
	}
	return rows.Err()
}

// FlushSamples writes changed samples in one transaction.
func (s *Store) FlushSamples() error {
	b := &s.samples
	b.mu.Lock()
	type row struct {
		t, shape string
		ts       int64
		p        []byte
	}
	var rows []row
	for t, list := range b.m {
		for _, x := range list {
			if x.dirty {
				rows = append(rows, row{t, x.shape, x.ts, append([]byte(nil), x.payload...)})
				x.dirty = false
			}
		}
	}
	gone := b.gone
	b.gone = nil
	b.mu.Unlock()
	if len(rows) == 0 && len(gone) == 0 {
		return nil
	}
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, g := range gone {
		if _, err := tx.Exec(`DELETE FROM payload_samples WHERE topic=? AND shape=?`, g.topic, g.shape); err != nil {
			return err
		}
	}
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO payload_samples(topic, shape, ts, payload) VALUES (?,?,?,?)
			ON CONFLICT(topic, shape) DO UPDATE SET ts=excluded.ts, payload=excluded.payload`, r.t, r.shape, r.ts, r.p); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type SampleInfo struct {
	Topic      string  `json:"topic"`
	Mappings   []int64 `json:"mappings"`   // device types on this topic
	TS         int64   `json:"ts"`         // newest message
	Shapes     int     `json:"shapes"`     // kinds of message seen
	Structured bool    `json:"structured"` // some kind has records or text: a candidate for a mapping
	// Takers are the device types that take at least one kept kind of
	// message here; a type in Mappings but not here gets none of them (H5).
	Takers []int64 `json:"takers"`
}

func (s *Store) Samples() []SampleInfo {
	b := &s.samples
	b.mu.Lock()
	out := make([]SampleInfo, 0, len(b.m))
	payloads := make([][][]byte, 0, len(b.m))
	for t, list := range b.m {
		si := SampleInfo{Topic: t, Shapes: len(list)}
		var ps [][]byte
		for _, x := range list {
			si.TS = max(si.TS, x.ts)
			si.Structured = si.Structured || structured(x.payload)
			ps = append(ps, x.payload)
		}
		out = append(out, si)
		payloads = append(payloads, ps)
	}
	b.mu.Unlock()
	for i := range out {
		out[i].Mappings, out[i].Takers = []int64{}, []int64{}
		for _, m := range s.MappingsFor(out[i].Topic) {
			out[i].Mappings = append(out[i].Mappings, m.ID)
		}
		for _, p := range payloads[i] {
			if m, _ := s.MappingForMessage(out[i].Topic, p); m != nil && !slices.Contains(out[i].Takers, m.ID) {
				out[i].Takers = append(out[i].Takers, m.ID)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Topic < out[j].Topic })
	return out
}

// Example is one kept message of a topic.
type Example struct {
	TS      int64
	Payload []byte
}

// Examples returns a topic's kept messages, one per shape, newest first.
func (s *Store) Examples(topic string) []Example {
	b := &s.samples
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Example
	for _, x := range b.m[topic] {
		out = append(out, Example{x.ts, append([]byte(nil), x.payload...)})
	}
	return out
}

// structured reports whether a payload is JSON with an array of objects or
// a non-numeric string somewhere.
func structured(p []byte) bool {
	doc, ok := decodeJSON(p)
	if !ok {
		return false
	}
	var walk func(v any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			for _, c := range x {
				if walk(c) {
					return true
				}
			}
		case []any:
			for _, c := range x {
				if _, ok := c.(map[string]any); ok {
					return true
				}
				if walk(c) {
					return true
				}
			}
		case string:
			_, num := parseNumber(strings.TrimSpace(x))
			return !num
		}
		return false
	}
	return walk(doc)
}

func decodeJSON(p []byte) (any, bool) {
	p = bytes.TrimSpace(p)
	if len(p) == 0 || (p[0] != '{' && p[0] != '[') {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(p))
	dec.UseNumber()
	var doc any
	if dec.Decode(&doc) != nil {
		return nil, false
	}
	return doc, true
}

// ---------------------------------------------------------------- mappings (F1)

// MapSpec says how to read a payload. Paths are dot-separated keys from the
// payload root; the records path ends in "[]" and a field inside a record
// is written under it ("data.imp[].category"). Fields outside the records
// apply to every record of the message.
type MapSpec struct {
	Records string `json:"records"` // "" = the whole payload is one record
	Device  string `json:"device"`  // "" = the MQTT topic is the device
	// DeviceLevel takes the device id from a level of the topic instead,
	// counted from 1: level 2 of a/b/c is b (H1). 0 = not used.
	DeviceLevel  int      `json:"device_level,omitempty"`
	Time         string   `json:"time"`     // "" = receipt time
	Zone         string   `json:"zone"`     // for zone-less times; "" = UTC
	Labels       []string `json:"labels"`   // text fields to group and filter by
	Measures     []string `json:"measures"` // numeric fields
	OfflineAfter int64    `json:"offline_after"`
	Location     string   `json:"location"` // field giving the device's location (G1); "" = none
	// When tells device types on one topic apart (F10): every condition
	// must hold for a message to be this type. Empty: any message.
	When []Condition `json:"when"`
}

// Condition tests one field of the message, outside the records list:
// equal to one of Equals, or present at all when Equals is empty.
type Condition struct {
	Path   string   `json:"path"`
	Equals []string `json:"equals"`
}

func (sp *MapSpec) accepts(doc any) bool {
	for _, c := range sp.When {
		v, ok := lookup(doc, c.Path)
		if !ok || v == nil {
			return false
		}
		if len(c.Equals) > 0 && !slices.Contains(c.Equals, scalarString(v)) {
			return false
		}
	}
	return true
}

type Mapping struct {
	ID      int64   `json:"id"`
	Name    string  `json:"name"`
	Filter  string  `json:"filter"`
	Spec    MapSpec `json:"spec"`
	Owner   string  `json:"owner,omitempty"`
	OwnerID int64   `json:"-"`
	Updated int64   `json:"updated"`
	loc     *time.Location
}

var errNoMapping = errors.New("no such mapping")

func validPath(p string) bool {
	if p == "" || len(p) > 200 {
		return false
	}
	for _, seg := range strings.Split(p, ".") {
		if strings.TrimSuffix(seg, "[]") == "" || strings.Contains(strings.TrimSuffix(seg, "[]"), "[]") {
			return false
		}
	}
	return true
}

func (m *Mapping) validate() error {
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" || len(m.Name) > 100 {
		return badf("name must be 1-100 characters")
	}
	if !validFilter(m.Filter) {
		return badf("bad MQTT topic filter %q", m.Filter)
	}
	sp := &m.Spec
	if sp.Records != "" && (!validPath(sp.Records) || !strings.HasSuffix(sp.Records, "[]") || strings.Count(sp.Records, "[]") != 1) {
		return badf("records must be a path ending in [], e.g. data.items[]")
	}
	all := append(append([]string{}, sp.Labels...), sp.Measures...)
	for _, p := range []string{sp.Device, sp.Time, sp.Location} {
		if p != "" {
			all = append(all, p)
		}
	}
	seen := map[string]bool{}
	for _, p := range all {
		if !validPath(p) {
			return badf("bad field path %q", p)
		}
		if strings.Contains(p, "[]") && (sp.Records == "" || !strings.HasPrefix(p, sp.Records+".")) {
			return badf("field %q is inside a list that is not the records list", p)
		}
		if seen[p] {
			return badf("field %q has two roles", p)
		}
		seen[p] = true
	}
	if len(sp.When) > 10 {
		return badf("at most 10 conditions")
	}
	for i := range sp.When {
		if sp.When[i].Equals == nil {
			sp.When[i].Equals = []string{}
		}
	}
	for _, c := range sp.When {
		if !validPath(c.Path) || strings.Contains(c.Path, "[]") {
			return badf("condition field %q must be a path outside any list", c.Path)
		}
		if len(c.Equals) > 20 {
			return badf("at most 20 values in a condition")
		}
		for _, v := range c.Equals {
			if v == "" || len(v) > 200 {
				return badf("condition values must be 1-200 characters")
			}
		}
	}
	if sp.When == nil {
		sp.When = []Condition{}
	}
	// No measure or label is fine: the type then only tracks its devices'
	// status and message rate (H3).
	if sp.DeviceLevel != 0 {
		if sp.Device != "" {
			return badf("take the device id from a field or from a topic level, not both")
		}
		levels := strings.Split(m.Filter, "/")
		if sp.DeviceLevel < 0 || sp.DeviceLevel > 32 {
			return badf("device_level must be 1-32")
		}
		if sp.DeviceLevel > len(levels) && levels[len(levels)-1] != "#" {
			return badf("the topic filter has only %d levels, so it has no level %d", len(levels), sp.DeviceLevel)
		}
		for _, l := range levels[:min(sp.DeviceLevel-1, len(levels))] {
			if l == "#" {
				return badf("device_level %d lies under the filter's #, where topics may be shorter", sp.DeviceLevel)
			}
		}
	}
	if len(sp.Labels) > 20 || len(sp.Measures) > 50 {
		return badf("at most 20 labels and 50 measures")
	}
	if sp.Zone == "" {
		sp.Zone = "UTC"
	}
	loc, err := time.LoadLocation(sp.Zone)
	if err != nil {
		return badf("unknown time zone %q (use a name like Europe/Berlin)", sp.Zone)
	}
	m.loc = loc
	if sp.OfflineAfter <= 0 {
		sp.OfflineAfter = defaultOfflineAfter
	}
	return nil
}

// fieldName is how a field is called in events: relative to the record for
// fields inside it, the full path otherwise.
func (sp *MapSpec) fieldName(p string) string {
	if sp.Records != "" && strings.HasPrefix(p, sp.Records+".") {
		return strings.TrimPrefix(p, sp.Records+".")
	}
	return p
}

func lookup(v any, path string) (any, bool) {
	for _, seg := range strings.Split(path, ".") {
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = obj[seg]; !ok {
			return nil, false
		}
	}
	return v, true
}

// Event is one record of a mapped payload.
type Event struct {
	Mapping  int64
	Device   string // device key
	TS       int64
	Labels   map[string]string
	Measures map[string]float64
	Location string // the location field's value, if the mapping has one (G1)
	// Touch marks a message without records (a heartbeat): it only shows
	// the device is alive, and is not stored as a record.
	Touch bool
}

// Extract turns one payload into events. tsErr reports an untrusted record
// time, which falls back to receipt time like readings do (B12).
func (m *Mapping) Extract(topic string, payload []byte, recv int64) (out []Event, tsErr error) {
	doc, ok := decodeJSON(payload)
	if !ok {
		return nil, nil
	}
	sp := &m.Spec
	defKey := topic // the device when no field names it
	if sp.DeviceLevel > 0 {
		lv := strings.Split(topic, "/")
		if sp.DeviceLevel > len(lv) || lv[sp.DeviceLevel-1] == "" {
			return nil, nil // the topic has no such level: no device to credit
		}
		defKey = lv[sp.DeviceLevel-1]
	}
	var records []any
	prefix := ""
	if sp.Records == "" {
		records = []any{doc}
	} else {
		prefix = sp.Records + "."
		arr, _ := lookup(doc, strings.TrimSuffix(sp.Records, "[]"))
		records, _ = arr.([]any)
	}
	get := func(rec any, p string) (any, bool) {
		if prefix != "" && strings.HasPrefix(p, prefix) {
			return lookup(rec, strings.TrimPrefix(p, prefix))
		}
		return lookup(doc, p)
	}
	for i, rec := range records {
		if i >= maxRecordsPerMsg {
			break
		}
		if _, isObj := rec.(map[string]any); !isObj && prefix != "" {
			continue
		}
		ev := Event{Mapping: m.ID, Device: defKey, TS: recv, Labels: map[string]string{}, Measures: map[string]float64{}}
		if sp.Device != "" {
			if v, ok := get(rec, sp.Device); ok {
				if s := scalarString(v); s != "" {
					ev.Device = s
				}
			}
		}
		if sp.Time != "" {
			if v, ok := get(rec, sp.Time); ok {
				if ts, err := m.recordTime(v, recv); err != nil {
					tsErr = fmt.Errorf("%s: field %q: %w; using receipt time", topic, sp.Time, err)
				} else {
					ev.TS = ts
				}
			}
		}
		if sp.Location != "" {
			if v, ok := get(rec, sp.Location); ok {
				ev.Location = scalarString(v)
			}
		}
		for _, p := range sp.Labels {
			if v, ok := get(rec, p); ok {
				if s := scalarString(v); s != "" {
					ev.Labels[sp.fieldName(p)] = s
				}
			}
		}
		for _, p := range sp.Measures {
			if v, ok := get(rec, p); ok {
				if f, ok := scalarNumber(v); ok {
					ev.Measures[sp.fieldName(p)] = f
				}
			}
		}
		out = append(out, ev)
	}
	// No records, but the message names its device outside the records:
	// the device is alive (F5).
	if len(out) == 0 && (sp.Device == "" || prefix == "" || !strings.HasPrefix(sp.Device, prefix)) {
		key := defKey
		if sp.Device != "" {
			v, ok := lookup(doc, sp.Device)
			if !ok {
				return nil, tsErr
			}
			if key = scalarString(v); key == "" {
				return nil, tsErr
			}
		}
		ev := Event{Mapping: m.ID, Device: key, TS: recv, Touch: true}
		if sp.Location != "" && (prefix == "" || !strings.HasPrefix(sp.Location, prefix)) {
			if v, ok := lookup(doc, sp.Location); ok {
				ev.Location = scalarString(v)
			}
		}
		out = append(out, ev)
	}
	return out, tsErr
}

func (m *Mapping) recordTime(v any, recv int64) (int64, error) {
	var s string
	switch x := v.(type) {
	case json.Number:
		s = x.String()
	case string:
		s = x
	default:
		return 0, fmt.Errorf("unsupported type %T", v)
	}
	loc := m.loc
	if loc == nil {
		loc = time.UTC
	}
	ms, err := parseAbsTimeIn(s, loc)
	if err != nil {
		return 0, err
	}
	if ms < minValidTS {
		return 0, fmt.Errorf("in 1970 (clock never set?)")
	}
	if ms > recv+maxFutureSkew.Milliseconds() {
		return 0, fmt.Errorf("more than %s in the future", maxFutureSkew)
	}
	return ms, nil
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}

func scalarNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		return parseNumber(x.String())
	case string:
		return parseNumber(strings.TrimSpace(x))
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

const mappingSelect = `SELECT m.id, m.name, m.filter, m.spec, COALESCE(m.owner, 0), COALESCE(u.name, ''), m.updated
	FROM mappings m LEFT JOIN users u ON u.id = m.owner`

func scanMapping(sc interface{ Scan(...any) error }) (*Mapping, error) {
	m := &Mapping{}
	var spec string
	if err := sc.Scan(&m.ID, &m.Name, &m.Filter, &spec, &m.OwnerID, &m.Owner, &m.Updated); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(spec), &m.Spec); err != nil {
		return nil, fmt.Errorf("mapping %d: %w", m.ID, err)
	}
	if err := m.validate(); err != nil {
		log.Printf("mapping %d (%s): %v", m.ID, m.Name, err)
	}
	return m, nil
}

// loadMappings refreshes the in-memory mapping list used at ingest.
func (s *Store) loadMappings() error {
	rows, err := s.w.Query(mappingSelect + ` ORDER BY m.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ms []*Mapping
	for rows.Next() {
		m, err := scanMapping(rows)
		if err != nil {
			return err
		}
		ms = append(ms, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.mappings = ms
	s.mu.Unlock()
	return nil
}

func (s *Store) Mappings() []*Mapping {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mappings
}

// MappingsFor returns the device types whose filter matches topic, in the
// order messages are tried: those with conditions first, then by id (F10).
func (s *Store) MappingsFor(topic string) []*Mapping {
	s.mu.RLock()
	var out []*Mapping
	for _, m := range s.mappings {
		if topicMatches(m.Filter, topic) {
			out = append(out, m)
		}
	}
	s.mu.RUnlock()
	sort.SliceStable(out, func(i, j int) bool {
		return len(out[i].Spec.When) > 0 && len(out[j].Spec.When) == 0
	})
	return out
}

// MappingForMessage picks the device type of one message: the first of
// MappingsFor whose conditions hold. claimed reports that the topic has
// device types at all, even when none took this message.
func (s *Store) MappingForMessage(topic string, payload []byte) (m *Mapping, claimed bool) {
	ms := s.MappingsFor(topic)
	if len(ms) == 0 {
		return nil, false
	}
	doc, ok := decodeJSON(payload)
	if !ok {
		return nil, true
	}
	for _, m := range ms {
		if m.Spec.accepts(doc) {
			return m, true
		}
	}
	return nil, true
}

func (s *Store) Mapping(id int64) (*Mapping, error) {
	for _, m := range s.Mappings() {
		if m.ID == id {
			return m, nil
		}
	}
	return nil, errNoMapping
}

func (s *Store) SaveMapping(m *Mapping, owner Ident) error {
	if err := m.validate(); err != nil {
		return err
	}
	// A copy of another type's filter and conditions would never get a
	// message: the older one takes them all (H5).
	when, _ := json.Marshal(m.Spec.When)
	for _, o := range s.Mappings() {
		ow, _ := json.Marshal(o.Spec.When)
		if o.ID != m.ID && o.Filter == m.Filter && string(ow) == string(when) {
			return badf("device type %q (id %d) has the same filter %s and the same conditions, and only the older of the two ever gets a message; delete one, or give them conditions that tell them apart",
				o.Name, o.ID, o.Filter)
		}
	}
	spec, _ := json.Marshal(m.Spec)
	m.Updated = time.Now().UnixMilli()
	if m.ID == 0 {
		var ownerID any
		if owner.ID != 0 {
			ownerID = owner.ID
		}
		res, err := s.w.Exec(`INSERT INTO mappings(name, filter, spec, owner, updated) VALUES (?,?,?,?,?)`,
			m.Name, m.Filter, string(spec), ownerID, m.Updated)
		if err != nil {
			return err
		}
		m.ID, _ = res.LastInsertId()
		m.OwnerID, m.Owner = owner.ID, owner.Name
	} else {
		res, err := s.w.Exec(`UPDATE mappings SET name=?, filter=?, spec=?, updated=? WHERE id=?`,
			m.Name, m.Filter, string(spec), m.Updated, m.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoMapping
		}
	}
	return s.loadMappings()
}

// DeleteMapping removes a mapping with its devices, events and aggregates.
func (s *Store) DeleteMapping(id int64) error {
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM events WHERE device IN (SELECT id FROM devices WHERE mapping=?)`,
		`DELETE FROM event_agg WHERE device IN (SELECT id FROM devices WHERE mapping=?)`,
		`DELETE FROM devices WHERE mapping=?`,
		`DELETE FROM mappings WHERE id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.devCache.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), strconv.FormatInt(id, 10)+"\x00") {
			s.devCache.Delete(k)
		}
		return true
	})
	return s.loadMappings()
}

// DeleteSeriesUnder removes the flattened series an MQTT filter produced
// before it was mapped (F7): every topic the filter matches, and below.
func (s *Store) DeleteSeriesUnder(filter string) (int, error) {
	below := strings.TrimSuffix(filter, "/#") + "/#"
	var ids []int64
	var names []string
	for _, t := range s.Topics() {
		if topicMatches(filter, t.Name) || topicMatches(below, t.Name) {
			ids = append(ids, t.ID)
			names = append(names, t.Name)
		}
	}
	for _, id := range ids {
		tx, err := s.w.Begin()
		if err != nil {
			return 0, err
		}
		for _, q := range []string{`DELETE FROM readings WHERE topic=?`, `DELETE FROM rollups WHERE topic=?`, `DELETE FROM topics WHERE id=?`} {
			if _, err := tx.Exec(q, id); err != nil {
				tx.Rollback()
				return 0, err
			}
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
	}
	s.mu.Lock()
	for _, n := range names {
		delete(s.topics, n)
	}
	s.mu.Unlock()
	return len(ids), nil
}

// ---------------------------------------------------------------- devices (F5)

type Device struct {
	ID          int64   `json:"id"`
	Mapping     int64   `json:"mapping"`
	MappingName string  `json:"mapping_name"`
	Key         string  `json:"key"`
	Name        string  `json:"name"`
	FirstSeen   int64   `json:"first_seen"`
	LastSeen    int64   `json:"last_seen"`
	Online      bool    `json:"online"`
	PerMinute   float64 `json:"per_minute"` // records in the last hour / 60
	// OfflineAfter is how long the device may stay silent before it counts
	// as offline, in seconds: its own setting, or the mapping's default.
	OfflineAfter int64         `json:"offline_after"`
	OfflineOwn   bool          `json:"offline_after_own"` // set on the device itself
	own          sql.NullInt64 // the device's own setting, as stored
	// Location is the one set by hand, or else the latest value of the
	// device type's location field (G1).
	Location        string         `json:"location"`
	LocationOwn     bool           `json:"location_own"`     // set by hand
	LocationPayload string         `json:"location_payload"` // from the messages
	ownLoc, payLoc  sql.NullString // as stored
	Labels          []string       `json:"labels"`
	Measures        []string       `json:"measures"`
}

var errNoDevice = errors.New("no such device")

func (s *Store) Devices(ctx context.Context, only map[int64]bool) ([]Device, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT d.id, d.mapping, d.key, d.name, d.first_seen, d.last_seen, d.offline_after, d.location, d.payload_location,
		(SELECT count(*) FROM events e WHERE e.device=d.id AND e.ts>=?) FROM devices d ORDER BY d.name, d.id`,
		time.Now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	now := time.Now().UnixMilli()
	for rows.Next() {
		var d Device
		var n int64
		if err := rows.Scan(&d.ID, &d.Mapping, &d.Key, &d.Name, &d.FirstSeen, &d.LastSeen, &d.own, &d.ownLoc, &d.payLoc, &n); err != nil {
			return nil, err
		}
		if only != nil && !only[d.ID] {
			continue
		}
		d.PerMinute = float64(n) / 60
		s.fillDevice(&d, now)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) fillDevice(d *Device, now int64) {
	d.Labels, d.Measures = []string{}, []string{}
	d.LocationPayload = d.payLoc.String
	d.Location, d.LocationOwn = d.LocationPayload, false
	if d.ownLoc.Valid && d.ownLoc.String != "" {
		d.Location, d.LocationOwn = d.ownLoc.String, true
	}
	defer func() {
		if d.own.Valid && d.own.Int64 > 0 {
			d.OfflineAfter, d.OfflineOwn = d.own.Int64, true
		}
		if d.OfflineAfter <= 0 {
			d.OfflineAfter = defaultOfflineAfter
		}
		d.Online = now-d.LastSeen <= d.OfflineAfter*1000
	}()
	if m, err := s.Mapping(d.Mapping); err == nil {
		d.MappingName = m.Name
		d.OfflineAfter = m.Spec.OfflineAfter
		for _, p := range m.Spec.Labels {
			d.Labels = append(d.Labels, m.Spec.fieldName(p))
		}
		for _, p := range m.Spec.Measures {
			d.Measures = append(d.Measures, m.Spec.fieldName(p))
		}
	}
}

func (s *Store) Device(ctx context.Context, id int64) (Device, error) {
	var d Device
	var n int64
	err := s.r.QueryRowContext(ctx, `SELECT d.id, d.mapping, d.key, d.name, d.first_seen, d.last_seen, d.offline_after, d.location, d.payload_location,
		(SELECT count(*) FROM events e WHERE e.device=d.id AND e.ts>=?) FROM devices d WHERE d.id=?`,
		time.Now().Add(-time.Hour).UnixMilli(), id).Scan(&d.ID, &d.Mapping, &d.Key, &d.Name, &d.FirstSeen, &d.LastSeen, &d.own, &d.ownLoc, &d.payLoc, &n)
	if errors.Is(err, sql.ErrNoRows) {
		return d, errNoDevice
	}
	if err != nil {
		return d, err
	}
	d.PerMinute = float64(n) / 60
	s.fillDevice(&d, time.Now().UnixMilli())
	return d, nil
}

const maxOfflineAfter = 30 * 24 * 3600 // seconds

// SetDeviceOffline sets how long a device may stay silent before it counts
// as offline (F5); 0 goes back to the mapping's default.
func (s *Store) SetDeviceOffline(id, seconds int64) error {
	if seconds != 0 && (seconds < 10 || seconds > maxOfflineAfter) {
		return badf("offline_after must be between 10 seconds and 30 days")
	}
	var v any
	if seconds != 0 {
		v = seconds
	}
	res, err := s.w.Exec(`UPDATE devices SET offline_after=? WHERE id=?`, v, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoDevice
	}
	return nil
}

// migrateDevices adds columns that devices tables made by earlier versions
// lack.
func (s *Store) migrateDevices() error {
	rows, err := s.w.Query(`SELECT name FROM pragma_table_info('devices')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		have[n] = true
	}
	rows.Close() // one writer connection: free it before the next statement
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range []string{"offline_after INTEGER", "location TEXT", "payload_location TEXT"} {
		if !have[strings.Fields(c)[0]] {
			if _, err := s.w.Exec(`ALTER TABLE devices ADD COLUMN ` + c); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetDeviceLocation sets a device's location by hand (G1); "" clears it, so
// the location from its messages shows again. Only locations that devices'
// messages report may be picked, so names stay consistent (G5).
func (s *Store) SetDeviceLocation(id int64, loc string) error {
	loc = strings.TrimSpace(loc)
	if loc != "" {
		var one int
		err := s.r.QueryRow(`SELECT 1 FROM devices WHERE payload_location=? LIMIT 1`, loc).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return badf("%q is not a location any device's messages report; pick one of those", loc)
		}
		if err != nil {
			return err
		}
	}
	var v any
	if loc != "" {
		v = loc
	}
	res, err := s.w.Exec(`UPDATE devices SET location=? WHERE id=?`, v, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoDevice
	}
	return nil
}

func (s *Store) RenameDevice(id int64, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return badf("name must be 1-100 characters")
	}
	res, err := s.w.Exec(`UPDATE devices SET name=? WHERE id=?`, name, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoDevice
	}
	return nil
}

// deviceID finds or creates the device row inside the writer transaction.
func (s *Store) deviceID(tx *sql.Tx, mapping int64, key string, ts int64) (int64, bool, error) {
	ck := strconv.FormatInt(mapping, 10) + "\x00" + key
	if v, ok := s.devCache.Load(ck); ok {
		return v.(int64), false, nil
	}
	var id int64
	err := tx.QueryRow(`INSERT INTO devices(mapping, key, name, first_seen, last_seen) VALUES (?,?,?,?,?)
		ON CONFLICT(mapping, key) DO UPDATE SET key=excluded.key RETURNING id`, mapping, key, key, ts, ts).Scan(&id)
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// writeEvents stores events in the writer's transaction. Late events, older
// than the aggregate watermark, also update their hour's aggregates.
func (s *Store) writeEvents(tx *sql.Tx, evs []Event) (newDevices map[string]int64, err error) {
	if len(evs) == 0 {
		return nil, nil
	}
	wm, _, err := getMetaTx(tx, "events:wm")
	if err != nil {
		return nil, err
	}
	ins, err := tx.Prepare(`INSERT INTO events(device, ts, labels, measures) VALUES (?,?,?,?)`)
	if err != nil {
		return nil, err
	}
	defer ins.Close()
	newDevices = map[string]int64{}
	last := map[int64]int64{}
	type locAt struct {
		ts  int64
		loc string
	}
	locs := map[int64]locAt{} // newest location per device in this batch (G1)
	for _, ev := range evs {
		id, created, err := s.deviceID(tx, ev.Mapping, ev.Device, ev.TS)
		if err != nil {
			return nil, err
		}
		if created {
			newDevices[strconv.FormatInt(ev.Mapping, 10)+"\x00"+ev.Device] = id
		}
		if ev.Location != "" {
			if l, ok := locs[id]; !ok || ev.TS >= l.ts {
				locs[id] = locAt{ev.TS, ev.Location}
			}
		}
		if ev.Touch {
			if ev.TS > last[id] {
				last[id] = ev.TS
			}
			continue
		}
		lb, _ := json.Marshal(ev.Labels)
		ms, _ := json.Marshal(ev.Measures)
		if _, err := ins.Exec(id, ev.TS, string(lb), string(ms)); err != nil {
			return nil, err
		}
		if ev.TS > last[id] {
			last[id] = ev.TS
		}
		if ev.TS < wm {
			if err := patchEventAgg(tx, id, ev); err != nil {
				return nil, err
			}
		}
	}
	for id, ts := range last {
		if _, err := tx.Exec(`UPDATE devices SET last_seen=max(last_seen, ?), first_seen=min(first_seen, ?) WHERE id=?`, ts, ts, id); err != nil {
			return nil, err
		}
	}
	for id, l := range locs {
		if _, err := tx.Exec(`UPDATE devices SET payload_location=? WHERE id=?`, l.loc, id); err != nil {
			return nil, err
		}
	}
	return newDevices, nil
}

func patchEventAgg(tx *sql.Tx, device int64, ev Event) error {
	h := ev.TS / hourMS * hourMS
	up := func(lk, lv, m string, v float64) error {
		_, err := tx.Exec(`INSERT INTO event_agg(device, ts, lk, lv, m, n, sum, min, max) VALUES (?,?,?,?,?,1,?,?,?)
			ON CONFLICT(device, ts, lk, lv, m) DO UPDATE SET n=n+1, sum=sum+excluded.sum,
			min=min(min, excluded.min), max=max(max, excluded.max)`, device, h, lk, lv, m, v, v, v)
		return err
	}
	groups := [][2]string{{"", ""}}
	for k, v := range ev.Labels {
		groups = append(groups, [2]string{k, v})
	}
	for _, g := range groups {
		if err := up(g[0], g[1], "", 0); err != nil {
			return err
		}
		for m, v := range ev.Measures {
			if err := up(g[0], g[1], m, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- aggregates and retention (F9)

// AggregateEvents rolls closed hours of events into event_agg, at most a
// day per step.
func (s *Store) AggregateEvents(now time.Time) error {
	end := now.Add(-rollupGrace).UnixMilli() / hourMS * hourMS
	for {
		tx, err := s.w.Begin()
		if err != nil {
			return err
		}
		wm, ok, err := getMetaTx(tx, "events:wm")
		if err != nil {
			tx.Rollback()
			return err
		}
		if !ok {
			var first sql.NullInt64
			if err := tx.QueryRow(`SELECT min(ts) FROM events`).Scan(&first); err != nil {
				tx.Rollback()
				return err
			}
			wm = end
			if first.Valid && first.Int64/hourMS*hourMS < end {
				wm = first.Int64 / hourMS * hourMS
			}
		}
		hi := min(end, wm+24*hourMS)
		if wm < hi {
			for _, q := range []string{
				// all records: count, then each measure
				`INSERT OR REPLACE INTO event_agg SELECT device, ts/3600000*3600000, '', '', '', count(*), 0, 0, 0
					FROM events WHERE ts>=?1 AND ts<?2 GROUP BY 1, 2`,
				`INSERT OR REPLACE INTO event_agg SELECT e.device, e.ts/3600000*3600000, '', '', m.key, count(*), sum(m.value), min(m.value), max(m.value)
					FROM events e, json_each(e.measures) m WHERE e.ts>=?1 AND e.ts<?2 GROUP BY 1, 2, 5`,
				// per label value
				`INSERT OR REPLACE INTO event_agg SELECT e.device, e.ts/3600000*3600000, l.key, l.value, '', count(*), 0, 0, 0
					FROM events e, json_each(e.labels) l WHERE e.ts>=?1 AND e.ts<?2 GROUP BY 1, 2, 3, 4`,
				`INSERT OR REPLACE INTO event_agg SELECT e.device, e.ts/3600000*3600000, l.key, l.value, m.key, count(*), sum(m.value), min(m.value), max(m.value)
					FROM events e, json_each(e.labels) l, json_each(e.measures) m WHERE e.ts>=?1 AND e.ts<?2 GROUP BY 1, 2, 3, 4, 5`,
			} {
				if _, err := tx.Exec(q, wm, hi); err != nil {
					tx.Rollback()
					return err
				}
			}
			wm = hi
		}
		if err := setMeta(tx, "events:wm", wm); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if wm >= end {
			return nil
		}
	}
}

// RetainEvents deletes events older than keep, never before they are
// aggregated, and records the cut for queries.
func (s *Store) RetainEvents(now time.Time, keep time.Duration) error {
	if keep <= 0 {
		return nil
	}
	wm, _ := s.meta("events:wm")
	// Whole hours only, so every hour is answered either by its events or
	// by its aggregate, never half by each.
	cut := min(now.UnixMilli()-keep.Milliseconds(), wm) / hourMS * hourMS
	for {
		res, err := s.w.Exec(`DELETE FROM events WHERE id IN (SELECT id FROM events WHERE ts<? LIMIT 5000)`, cut)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n < 5000 {
			break
		}
	}
	_, err := s.w.Exec(`INSERT INTO meta(k,v) VALUES('events:cut',?) ON CONFLICT(k) DO UPDATE SET v=max(v, excluded.v)`, cut)
	return err
}

// ---------------------------------------------------------------- queries (F6)

// EventRow is one stored record.
type EventRow struct {
	TS       int64              `json:"ts"`
	Labels   map[string]string  `json:"labels"`
	Measures map[string]float64 `json:"measures"`
}

func (s *Store) DeviceEvents(ctx context.Context, device, from, to int64, limit int) ([]EventRow, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT ts, labels, measures FROM events WHERE device=? AND ts>=? AND ts<?
		ORDER BY ts DESC, id DESC LIMIT ?`, device, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventRow{}
	for rows.Next() {
		var r EventRow
		var lb, ms string
		if err := rows.Scan(&r.TS, &lb, &ms); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(lb), &r.Labels)
		json.Unmarshal([]byte(ms), &r.Measures)
		out = append(out, r)
	}
	return out, rows.Err()
}

// EventQuery asks for one aggregate of a device's records over [From, To):
// Measure "" counts records; Group splits by a label; Bucket > 0 splits by
// time; Filter keeps records whose labels have the given values.
type EventQuery struct {
	Device   int64
	From, To int64
	Measure  string
	Agg      string // count, sum, avg, min, max
	Group    string
	Bucket   int64
	Filter   map[string]string
}

type EventPoint struct {
	Group string   `json:"group,omitempty"`
	TS    int64    `json:"ts,omitempty"`
	Value *float64 `json:"value"`
	N     int64    `json:"n"`
}

type EventResult struct {
	Points []EventPoint `json:"points"`
	// Partial is set when part of the range is past the events' retention
	// and the query needs per-record detail (a filter, or a bucket under
	// an hour), so that part was left out.
	Partial bool `json:"partial"`
}

var validAggs = map[string]bool{"count": true, "sum": true, "avg": true, "min": true, "max": true}

type evAgg struct {
	n             int64
	sum, min, max float64
}

func (a *evAgg) merge(n int64, sum, mn, mx float64) {
	if n == 0 {
		return
	}
	if a.n == 0 {
		a.min, a.max = mn, mx
	} else {
		a.min, a.max = min(a.min, mn), max(a.max, mx)
	}
	a.n += n
	a.sum += sum
}

func (a evAgg) value(agg string) *float64 {
	var v float64
	switch agg {
	case "count":
		v = float64(a.n)
		return &v
	case "sum":
		v = a.sum
	case "avg":
		if a.n == 0 {
			return nil
		}
		v = a.sum / float64(a.n)
	case "min":
		v = a.min
	case "max":
		v = a.max
	}
	if a.n == 0 {
		return nil
	}
	return &v
}

func sqlString(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

func jsonKey(k string) string {
	b, _ := json.Marshal(k)
	return "$." + string(b)
}

func (s *Store) QueryEvents(ctx context.Context, q EventQuery) (EventResult, error) {
	var res EventResult
	if !validAggs[q.Agg] {
		return res, badf("agg must be count, sum, avg, min or max")
	}
	if q.Agg != "count" && q.Measure == "" {
		return res, badf("give a measure for %s", q.Agg)
	}
	cut, _ := s.meta("events:cut")
	type key struct {
		g string
		t int64
	}
	acc := map[key]*evAgg{}
	add := func(g string, t, n int64, sum, mn, mx float64) {
		k := key{g, t}
		a := acc[k]
		if a == nil {
			a = &evAgg{}
			acc[k] = a
		}
		a.merge(n, sum, mn, mx)
	}
	bucketExpr := "0"
	if q.Bucket > 0 {
		bucketExpr = fmt.Sprintf("ts/%d*%d", q.Bucket, q.Bucket)
	}

	// Part past retention: hourly aggregates, if the query allows it.
	if q.From < cut {
		// Aggregates hold whole hours: an hour cut by either end of the
		// range is left out and the result marked partial.
		from := (q.From + hourMS - 1) / hourMS * hourMS
		aggTo := min(q.To, cut) / hourMS * hourMS
		usable := len(q.Filter) == 0 && (q.Bucket == 0 || q.Bucket%hourMS == 0)
		if !usable || from != q.From || (q.To < cut && aggTo != q.To) {
			res.Partial = true
		}
		if usable && from < aggTo {
			rows, err := s.r.QueryContext(ctx, `SELECT lv, `+bucketExpr+`, sum(n), sum(sum), min(min), max(max) FROM event_agg
				WHERE device=? AND ts>=? AND ts<? AND lk=? AND m=? GROUP BY 1, 2`, q.Device, from, aggTo, q.Group, q.Measure)
			if err != nil {
				return res, err
			}
			for rows.Next() {
				var g string
				var t, n int64
				var sum, mn, mx float64
				if err := rows.Scan(&g, &t, &n, &sum, &mn, &mx); err != nil {
					rows.Close()
					return res, err
				}
				add(g, t, n, sum, mn, mx)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return res, err
			}
		}
		q.From = max(q.From, cut)
	}

	// Part within retention: the events themselves. Label and measure
	// names go in as SQL string literals (quotes doubled); values as args.
	if q.From < q.To {
		groupExpr := "''"
		if q.Group != "" {
			groupExpr = "COALESCE(json_extract(labels, " + sqlString(jsonKey(q.Group)) + "), '')"
		}
		valExpr, where := "0", ""
		if q.Measure != "" {
			valExpr = "json_extract(measures, " + sqlString(jsonKey(q.Measure)) + ")"
			where = " AND " + valExpr + " IS NOT NULL"
		}
		args := []any{q.Device, q.From, q.To}
		keys := make([]string, 0, len(q.Filter))
		for k := range q.Filter {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			where += " AND json_extract(labels, " + sqlString(jsonKey(k)) + ") = ?"
			args = append(args, q.Filter[k])
		}
		sqlq := `SELECT ` + groupExpr + `, ` + bucketExpr + `, count(*), COALESCE(sum(v), 0), COALESCE(min(v), 0), COALESCE(max(v), 0)
			FROM (SELECT ts, labels, ` + valExpr + ` AS v FROM events WHERE device=? AND ts>=? AND ts<?` + where + `) GROUP BY 1, 2`
		rows, err := s.r.QueryContext(ctx, sqlq, args...)
		if err != nil {
			return res, err
		}
		for rows.Next() {
			var g string
			var t, n int64
			var sum, mn, mx float64
			if err := rows.Scan(&g, &t, &n, &sum, &mn, &mx); err != nil {
				rows.Close()
				return res, err
			}
			add(g, t, n, sum, mn, mx)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
	}

	for k, a := range acc {
		p := EventPoint{Group: k.g, Value: a.value(q.Agg), N: a.n}
		if q.Bucket > 0 {
			p.TS = k.t
		}
		res.Points = append(res.Points, p)
	}
	if res.Points == nil {
		res.Points = []EventPoint{}
	}
	sort.Slice(res.Points, func(i, j int) bool {
		a, b := res.Points[i], res.Points[j]
		if a.TS != b.TS {
			return a.TS < b.TS
		}
		if q.Group != "" && q.Bucket == 0 {
			return a.N > b.N // biggest groups first
		}
		return a.Group < b.Group
	})
	return res, nil
}

// ---------------------------------------------------------------- device query (G2)

// DeviceFilter picks devices by status, device type and location (G2).
type DeviceFilter struct {
	Status   string `json:"status,omitempty"`   // "", "online" or "offline"
	Mapping  int64  `json:"mapping,omitempty"`  // device type; 0 = any
	Location string `json:"location,omitempty"` // the whole location, any case; "-" = none; "" = any
}

func (f DeviceFilter) validate() error {
	if f.Status != "" && f.Status != "online" && f.Status != "offline" {
		return badf("status must be online or offline")
	}
	if len(f.Location) > 200 {
		return badf("location filter too long")
	}
	return nil
}

// Match reports whether d passes the filter.
func (f DeviceFilter) Match(d *Device) bool {
	return f.MatchPlace(d) && (f.Status == "" || d.Online == (f.Status == "online"))
}

// MatchPlace is Match without the status: which devices a filter can ever
// show, so what a device-list widget on a public dashboard lets guests see.
func (f DeviceFilter) MatchPlace(d *Device) bool {
	if f.Mapping != 0 && d.Mapping != f.Mapping {
		return false
	}
	switch loc := strings.TrimSpace(f.Location); loc {
	case "":
		return true
	case "-":
		return d.Location == ""
	default:
		return strings.EqualFold(d.Location, loc)
	}
}
