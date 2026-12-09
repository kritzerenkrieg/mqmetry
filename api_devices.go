package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTP side of devices and payload mapping (phase F). Mappings may be made
// by any logged-in user and changed by their creator or an admin (F4, C12).
// Devices are readable by users; guests only read devices that have a widget
// on a public dashboard.

func registerDeviceRoutes(mux *http.ServeMux, a *api) {
	mux.HandleFunc("GET /api/samples", a.need(roleUser, a.listSamples))
	mux.HandleFunc("GET /api/sample", a.need(roleUser, a.getSample))
	mux.HandleFunc("GET /api/mappings", a.need(roleUser, a.listMappings))
	mux.HandleFunc("POST /api/mappings", a.need(roleUser, a.createMapping))
	mux.HandleFunc("POST /api/mappings/preview", a.need(roleUser, a.previewMapping))
	mux.HandleFunc("PUT /api/mappings/{id}", a.need(roleUser, a.updateMapping))
	mux.HandleFunc("DELETE /api/mappings/{id}", a.need(roleUser, a.deleteMapping))
	mux.HandleFunc("POST /api/mappings/{id}/delete-old-series", a.need(roleUser, a.deleteOldSeries))
	mux.HandleFunc("GET /api/devices", a.need(roleGuest, a.listDevices))
	mux.HandleFunc("GET /api/devices/{id}", a.need(roleGuest, a.getDevice))
	mux.HandleFunc("PUT /api/devices/{id}", a.need(roleUser, a.renameDevice))
	mux.HandleFunc("GET /api/devices/{id}/records", a.need(roleGuest, a.deviceRecords))
	mux.HandleFunc("GET /api/devices/{id}/query", a.need(roleGuest, a.deviceQuery))
}

func canEditMapping(id Ident, m *Mapping) bool {
	return id.Role == roleAdmin || (id.Role == roleUser && m.OwnerID == id.ID)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		jsonError(w, "bad id", http.StatusBadRequest)
		return 0, false
	}
	return n, true
}

func (a *api) failDev(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, errNoMapping) || errors.Is(err, errNoDevice) {
		jsonError(w, err.Error(), http.StatusNotFound)
		return
	}
	a.fail(w, what, err)
}

// ---------------------------------------------------------------- samples

func (a *api) listSamples(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, a.s.Samples())
}

type exampleOut struct {
	TS   int64           `json:"ts"`
	JSON json.RawMessage `json:"json,omitempty"` // the payload, when it is JSON
	Text string          `json:"text,omitempty"` // otherwise, as text
}

type sampleOut struct {
	Topic    string       `json:"topic"`
	Examples []exampleOut `json:"examples"` // one per kind of message, newest first (F3)
}

func (a *api) getSample(w http.ResponseWriter, r *http.Request) {
	topic := r.URL.Query().Get("topic")
	exs := a.s.Examples(topic)
	if len(exs) == 0 {
		jsonError(w, "no payload seen on this topic yet", http.StatusNotFound)
		return
	}
	out := sampleOut{Topic: topic}
	for _, e := range exs {
		x := exampleOut{TS: e.TS}
		if json.Valid(e.Payload) {
			x.JSON = e.Payload
		} else {
			x.Text = strings.ToValidUTF8(string(e.Payload), "\uFFFD")
		}
		out.Examples = append(out.Examples, x)
	}
	writeJSON(w, out)
}

// ---------------------------------------------------------------- mappings

type mappingIn struct {
	Name    string  `json:"name"`
	Filter  string  `json:"filter"`
	Spec    MapSpec `json:"spec"`
	ID      int64   `json:"id"`      // preview only: the device type being edited, if saved
	Topic   string  `json:"topic"`   // preview only: whose sample to read
	Example int     `json:"example"` // preview only: which kind of message, 0 = newest
}

func (a *api) listMappings(w http.ResponseWriter, _ *http.Request) {
	ms := a.s.Mappings()
	if ms == nil {
		ms = []*Mapping{}
	}
	writeJSON(w, ms)
}

type previewOut struct {
	Records []EventRow `json:"records"`
	Devices []string   `json:"devices"`
	Warning string     `json:"warning,omitempty"`
	Matches bool       `json:"matches"` // the filter matches the sample's topic
	Accepts bool       `json:"accepts"` // the conditions hold for this message
	Taken   string     `json:"taken,omitempty"`
}

// POST /api/mappings/preview: what a mapping would make of a topic's last
// payload, without saving anything (F4).
func (a *api) previewMapping(w http.ResponseWriter, r *http.Request) {
	var in mappingIn
	if !readJSON(w, r, &in) {
		return
	}
	m := &Mapping{Name: in.Name, Filter: in.Filter, Spec: in.Spec}
	if m.Name == "" {
		m.Name = "preview"
	}
	if err := m.validate(); err != nil {
		a.fail(w, "preview", err)
		return
	}
	exs := a.s.Examples(in.Topic)
	if in.Example < 0 || in.Example >= len(exs) {
		jsonError(w, "no such example message on this topic", http.StatusNotFound)
		return
	}
	p := exs[in.Example].Payload
	evs, tsErr := m.Extract(in.Topic, p, time.Now().UnixMilli())
	out := previewOut{Records: []EventRow{}, Devices: []string{}, Matches: topicMatches(in.Filter, in.Topic)}
	seen := map[string]bool{}
	for _, e := range evs {
		if !e.Touch && len(out.Records) < 50 {
			out.Records = append(out.Records, EventRow{TS: e.TS, Labels: e.Labels, Measures: e.Measures})
		}
		if !seen[e.Device] {
			seen[e.Device] = true
			out.Devices = append(out.Devices, e.Device)
		}
	}
	if tsErr != nil {
		out.Warning = tsErr.Error()
	}
	// Would this message reach the type being edited, or another one first?
	// Only asked when the filter takes the topic at all.
	if doc, ok := decodeJSON(p); ok && out.Matches {
		out.Accepts = m.Spec.accepts(doc)
		for _, other := range a.s.MappingsFor(in.Topic) {
			if other.ID == in.ID || !other.Spec.accepts(doc) {
				continue
			}
			if triedBefore(other, len(m.Spec.When) > 0, in.ID) {
				out.Taken = other.Name
				break
			}
		}
	}
	if !out.Accepts {
		out.Records, out.Devices = []EventRow{}, []string{}
	}
	writeJSON(w, out)
}

func (a *api) createMapping(w http.ResponseWriter, r *http.Request) {
	var in mappingIn
	if !readJSON(w, r, &in) {
		return
	}
	m := &Mapping{Name: in.Name, Filter: in.Filter, Spec: in.Spec}
	if !filterFitsTopic(w, in) {
		return
	}
	if err := a.s.SaveMapping(m, identOf(r)); err != nil {
		a.failDev(w, "create mapping", err)
		return
	}
	writeJSONCode(w, http.StatusCreated, m)
}

// filterFitsTopic refuses a type whose filter misses the topic it was made
// from (the dialog sends it as topic), which would make it take nothing (H5).
func filterFitsTopic(w http.ResponseWriter, in mappingIn) bool {
	if in.Topic != "" && validFilter(in.Filter) && !topicMatches(in.Filter, in.Topic) {
		jsonError(w, "the topic filter "+in.Filter+" does not match "+in.Topic+", the topic this device type is made from (+ stands for exactly one level, # for any number)", http.StatusBadRequest)
		return false
	}
	return true
}

func (a *api) mappingFor(w http.ResponseWriter, r *http.Request, edit bool) (*Mapping, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return nil, false
	}
	m, err := a.s.Mapping(id)
	if err != nil {
		a.failDev(w, "get mapping", err)
		return nil, false
	}
	if edit && !canEditMapping(identOf(r), m) {
		jsonError(w, "only its creator or an admin may change this mapping", http.StatusForbidden)
		return nil, false
	}
	return m, true
}

func (a *api) updateMapping(w http.ResponseWriter, r *http.Request) {
	old, ok := a.mappingFor(w, r, true)
	if !ok {
		return
	}
	var in mappingIn
	if !readJSON(w, r, &in) {
		return
	}
	m := &Mapping{ID: old.ID, Name: in.Name, Filter: in.Filter, Spec: in.Spec, Owner: old.Owner, OwnerID: old.OwnerID}
	if !filterFitsTopic(w, in) {
		return
	}
	if err := a.s.SaveMapping(m, identOf(r)); err != nil {
		a.failDev(w, "update mapping", err)
		return
	}
	writeJSON(w, m)
}

func (a *api) deleteMapping(w http.ResponseWriter, r *http.Request) {
	m, ok := a.mappingFor(w, r, true)
	if !ok {
		return
	}
	if err := a.s.DeleteMapping(m.ID); err != nil {
		a.failDev(w, "delete mapping", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/mappings/{id}/delete-old-series: removes the flattened series
// the mapping's topics produced before it existed (F7).
func (a *api) deleteOldSeries(w http.ResponseWriter, r *http.Request) {
	m, ok := a.mappingFor(w, r, true)
	if !ok {
		return
	}
	n, err := a.s.DeleteSeriesUnder(m.Filter)
	if err != nil {
		a.failDev(w, "delete old series", err)
		return
	}
	writeJSON(w, map[string]int{"deleted": n})
}

// ---------------------------------------------------------------- devices

func (a *api) deviceFor(w http.ResponseWriter, r *http.Request) (Device, bool) {
	id, ok := pathID(w, r)
	if !ok {
		return Device{}, false
	}
	d, err := a.s.Device(r.Context(), id)
	if err == nil && identOf(r).Role == roleGuest && !a.s.PublicDevice(&d) {
		err = errNoDevice
	}
	if err != nil {
		a.failDev(w, "get device", err)
		return Device{}, false
	}
	return d, true
}

// GET /api/devices?status=online|offline&mapping=<device type id>&location=<text>
// (G2); location matches the whole location, in any case, and "-" picks
// devices without one (G5).
func (a *api) listDevices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := DeviceFilter{Status: q.Get("status"), Location: q.Get("location")}
	if v := q.Get("mapping"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			jsonError(w, "mapping must be a device type id", http.StatusBadRequest)
			return
		}
		f.Mapping = n
	}
	if err := f.validate(); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	ds, err := a.s.Devices(r.Context(), nil)
	if err != nil {
		a.fail(w, "list devices", err)
		return
	}
	guest := identOf(r).Role == roleGuest
	out := ds[:0]
	for i := range ds {
		if f.Match(&ds[i]) && (!guest || a.s.PublicDevice(&ds[i])) {
			out = append(out, ds[i])
		}
	}
	writeJSON(w, out)
}

func (a *api) getDevice(w http.ResponseWriter, r *http.Request) {
	if d, ok := a.deviceFor(w, r); ok {
		writeJSON(w, d)
	}
}

// PUT /api/devices/{id} {"name": .., "offline_after": seconds|null}: either
// field may be left out; null offline_after goes back to the mapping's
// default. By the mapping's creator or an admin.
func (a *api) renameDevice(w http.ResponseWriter, r *http.Request) {
	d, ok := a.deviceFor(w, r)
	if !ok {
		return
	}
	if m, err := a.s.Mapping(d.Mapping); err != nil || !canEditMapping(identOf(r), m) {
		jsonError(w, "only the mapping's creator or an admin may change its devices", http.StatusForbidden)
		return
	}
	var in struct {
		Name         *string         `json:"name"`
		OfflineAfter json.RawMessage `json:"offline_after"`
		Location     json.RawMessage `json:"location"` // text, or null/"" to clear (G1)
	}
	if !readJSON(w, r, &in) {
		return
	}
	var offline *int64
	if len(in.OfflineAfter) > 0 {
		var v int64
		if string(in.OfflineAfter) != "null" {
			if err := json.Unmarshal(in.OfflineAfter, &v); err != nil || v == 0 {
				jsonError(w, "offline_after must be a whole number of seconds, or null for the mapping's default", http.StatusBadRequest)
				return
			}
		}
		offline = &v
	}
	var loc *string
	if len(in.Location) > 0 {
		var v string
		if string(in.Location) != "null" {
			if err := json.Unmarshal(in.Location, &v); err != nil {
				jsonError(w, "location must be text, or null to clear it", http.StatusBadRequest)
				return
			}
		}
		loc = &v
	}
	if in.Name == nil && offline == nil && loc == nil {
		jsonError(w, "give name, offline_after or location", http.StatusBadRequest)
		return
	}
	if loc != nil {
		if err := a.s.SetDeviceLocation(d.ID, *loc); err != nil {
			a.failDev(w, "update device", err)
			return
		}
	}
	if in.Name != nil {
		if err := a.s.RenameDevice(d.ID, *in.Name); err != nil {
			a.failDev(w, "rename device", err)
			return
		}
	}
	if offline != nil {
		if err := a.s.SetDeviceOffline(d.ID, *offline); err != nil {
			a.failDev(w, "update device", err)
			return
		}
	}
	d, err := a.s.Device(r.Context(), d.ID)
	if err != nil {
		a.failDev(w, "get device", err)
		return
	}
	writeJSON(w, d)
}

// GET /api/devices/{id}/records?from=&to=&limit=: newest records first.
func (a *api) deviceRecords(w http.ResponseWriter, r *http.Request) {
	d, ok := a.deviceFor(w, r)
	if !ok {
		return
	}
	from, to, ok := timeRange(w, r.URL.Query())
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := a.s.DeviceEvents(r.Context(), d.ID, from, to, limit)
	if err != nil {
		a.fail(w, "device records", err)
		return
	}
	writeJSON(w, rows)
}

// GET /api/devices/{id}/query?agg=&measure=&group=&bucket=&from=&to=&filter=label:value
func (a *api) deviceQuery(w http.ResponseWriter, r *http.Request) {
	d, ok := a.deviceFor(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	from, to, ok := timeRange(w, q)
	if !ok {
		return
	}
	eq := EventQuery{Device: d.ID, From: from, To: to, Measure: q.Get("measure"), Agg: q.Get("agg"), Group: q.Get("group")}
	if eq.Agg == "" {
		eq.Agg = "count"
	}
	if b := q.Get("bucket"); b != "" {
		if eq.Bucket = autoBucket(b, to-from); eq.Bucket <= 0 {
			jsonError(w, "bucket must be auto or a duration such as 1m, 1h or 1d", http.StatusBadRequest)
			return
		}
	}
	eq.Filter = map[string]string{}
	for _, f := range q["filter"] {
		k, v, ok := strings.Cut(f, ":")
		if !ok || k == "" {
			jsonError(w, "filter must be label:value", http.StatusBadRequest)
			return
		}
		eq.Filter[k] = v
	}
	res, err := a.s.QueryEvents(r.Context(), eq)
	if err != nil {
		a.fail(w, "device query", err)
		return
	}
	writeJSON(w, res)
}

// autoBucket parses a bucket width; "auto" picks a round width giving at
// most ~120 buckets over span (records are sparse; finer is mostly noise).
func autoBucket(s string, span int64) int64 {
	if s == "auto" {
		for _, b := range []int64{minuteMS, 5 * minuteMS, 15 * minuteMS, hourMS, 6 * hourMS, 24 * hourMS, 7 * 24 * hourMS} {
			if span/b <= 120 {
				return b
			}
		}
		return 30 * 24 * hourMS
	}
	d, err := parseDuration(s)
	if err != nil || d < time.Second {
		return 0
	}
	return d.Milliseconds()
}

// triedBefore reports whether device type o gets a message before a type
// with or without conditions and the given id (0: not saved yet, so last).
// Same order as MappingsFor.
func triedBefore(o *Mapping, hasWhen bool, id int64) bool {
	oWhen := len(o.Spec.When) > 0
	if oWhen != hasWhen {
		return oWhen
	}
	return id == 0 || o.ID < id
}
