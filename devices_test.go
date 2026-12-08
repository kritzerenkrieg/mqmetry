package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A made-up camera payload: one message carries a list of records.
const camPayload = `{"action": "send_data", "data": {"id": "cam-01", "imp": [
 {"id": 101, "category": "unknown", "dwell_see": 0, "dwell_notsee": 5, "bounding_width": 62, "bounding_height": 66, "face": 0, "timestamp": "2026-12-08 15:04:56"},
 {"id": 102, "category": "adult", "dwell_see": 3, "dwell_notsee": 1, "bounding_width": 40, "bounding_height": 50, "face": 1, "timestamp": "2026-12-08 15:04:57"}]}}`

func camMapping() *Mapping {
	return &Mapping{Name: "camera", Filter: "camera/events", Spec: MapSpec{
		Records:  "data.imp[]",
		Device:   "data.id",
		Time:     "data.imp[].timestamp",
		Zone:     "Europe/Berlin",
		Labels:   []string{"data.imp[].category", "data.imp[].face"},
		Measures: []string{"data.imp[].dwell_see", "data.imp[].dwell_notsee", "data.imp[].bounding_width", "data.imp[].bounding_height"},
	}}
}

func TestExtractCameraPayload(t *testing.T) {
	m := camMapping()
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	recv := time.Date(2026, 12, 8, 14, 5, 0, 0, time.UTC).UnixMilli()
	evs, tsErr := m.Extract("camera/events", []byte(camPayload), recv)
	if tsErr != nil {
		t.Fatal(tsErr)
	}
	if len(evs) != 2 {
		t.Fatalf("got %d records, want 2", len(evs))
	}
	e := evs[0]
	// 15:04:56 in Berlin (UTC+1 in December) is 14:04:56 UTC (F8).
	if want := time.Date(2026, 12, 8, 14, 4, 56, 0, time.UTC).UnixMilli(); e.TS != want {
		t.Errorf("ts %v, want %v", time.UnixMilli(e.TS).UTC(), time.UnixMilli(want).UTC())
	}
	if e.Device != "cam-01" {
		t.Errorf("device %q", e.Device)
	}
	if e.Labels["category"] != "unknown" || e.Labels["face"] != "0" || len(e.Labels) != 2 {
		t.Errorf("labels %v", e.Labels)
	}
	if e.Measures["dwell_notsee"] != 5 || e.Measures["bounding_height"] != 66 || len(e.Measures) != 4 {
		t.Errorf("measures %v", e.Measures)
	}
	if evs[1].Labels["category"] != "adult" || evs[1].Measures["dwell_see"] != 3 {
		t.Errorf("second record %+v", evs[1])
	}

	// Bad mappings are refused.
	for _, bad := range []func(*Mapping){
		func(m *Mapping) { m.Spec.Records = "data.imp" },
		func(m *Mapping) { m.Spec.Labels = append(m.Spec.Labels, "data.imp[].dwell_see") },
		func(m *Mapping) { m.Spec.Zone = "Mars/Olympus" },
		func(m *Mapping) { m.Spec.Measures = []string{"other[].x"} },
		func(m *Mapping) { m.Filter = "a/#/b" },
		func(m *Mapping) { m.Spec.Labels, m.Spec.Measures = nil, nil },
	} {
		m := camMapping()
		bad(m)
		if err := m.validate(); err == nil {
			t.Errorf("accepted bad mapping %+v", m.Spec)
		}
	}

	// Without a records list the whole payload is one record.
	one := &Mapping{Name: "env", Filter: "env/+", Spec: MapSpec{Labels: []string{"room"}, Measures: []string{"t"}}}
	if err := one.validate(); err != nil {
		t.Fatal(err)
	}
	evs, _ = one.Extract("env/a", []byte(`{"room":"lab","t":"21.5"}`), recv)
	if len(evs) != 1 || evs[0].Device != "env/a" || evs[0].Measures["t"] != 21.5 || evs[0].TS != recv {
		t.Errorf("single record %+v", evs)
	}
}

// writeEvents runs events through the real writer.
func writeEvs(t *testing.T, s *Store, evs []Event) {
	t.Helper()
	w := NewWriter(s, time.Hour, 1_000_000, 100, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	for _, e := range evs {
		w.Events() <- e
	}
	cancel()
	<-done
}

func TestSamplesSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.RecordSample("a/b", []byte("old"), 1)
	s.RecordSample("a/b", []byte(camPayload), 2)
	s.RecordSample("c", []byte("42"), 3)
	if err := s.FlushSamples(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts, p, ok := s.Sample("a/b")
	if !ok || ts != 2 || string(p) != camPayload {
		t.Fatalf("sample after restart: %v %d %q", ok, ts, p)
	}
	got := map[string]bool{}
	for _, si := range s.Samples() {
		got[si.Topic] = si.Structured
	}
	if !got["a/b"] || got["c"] {
		t.Errorf("structured flags %v", got)
	}
}

func bruteEv(evs []Event, from, to int64, group, measure string) map[string]evAgg {
	out := map[string]evAgg{}
	for _, e := range evs {
		if e.TS < from || e.TS >= to {
			continue
		}
		g := ""
		if group != "" {
			g = e.Labels[group]
		}
		v, ok := e.Measures[measure]
		if measure != "" && !ok {
			continue
		}
		a := out[g]
		a.merge(1, v, v, v)
		out[g] = a
	}
	return out
}

func TestEventQueriesAndAggregates(t *testing.T) {
	s := openTest(t)
	m := camMapping()
	if err := s.SaveMapping(m, Ident{Role: roleAdmin}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	base := now.Add(-50*time.Hour).UnixMilli() / hourMS * hourMS
	rng := rand.New(rand.NewSource(7))
	cats := []string{"adult", "child", "unknown"}
	var evs []Event
	for i := 0; i < 3000; i++ {
		ts := base + rng.Int63n(48*hourMS)
		evs = append(evs, Event{Mapping: m.ID, Device: "cam1", TS: ts,
			Labels:   map[string]string{"category": cats[rng.Intn(3)], "face": fmt.Sprint(rng.Intn(2))},
			Measures: map[string]float64{"dwell_see": float64(rng.Intn(20)), "bounding_width": 10 + rng.Float64()*90}})
	}
	// Records right after each hour start, so a cut that is not on an hour
	// would lose some.
	for h := int64(0); h < 48; h++ {
		evs = append(evs, Event{Mapping: m.ID, Device: "cam1", TS: base + h*hourMS + 1000,
			Labels: map[string]string{"category": "adult", "face": "0"}, Measures: map[string]float64{"dwell_see": 1, "bounding_width": 50}})
	}
	writeEvs(t, s, evs)
	ds, err := s.Devices(context.Background(), nil)
	if err != nil || len(ds) != 1 || ds[0].Key != "cam1" || ds[0].MappingName != "camera" {
		t.Fatalf("devices %+v %v", ds, err)
	}
	dev := ds[0].ID
	if want := []string{"category", "face"}; strings.Join(ds[0].Labels, ",") != strings.Join(want, ",") {
		t.Errorf("device labels %v", ds[0].Labels)
	}

	check := func(what string, from, to int64, group, measure, agg string) {
		t.Helper()
		res, err := s.QueryEvents(context.Background(), EventQuery{Device: dev, From: from, To: to, Group: group, Measure: measure, Agg: agg})
		if err != nil {
			t.Fatal(err)
		}
		want := bruteEv(evs, from, to, group, measure)
		if len(res.Points) != len(want) {
			t.Fatalf("%s: %d groups, want %d", what, len(res.Points), len(want))
		}
		for _, p := range res.Points {
			w := want[p.Group]
			if p.N != w.n || p.Value == nil || !near(*p.Value, *w.value(agg)) {
				t.Errorf("%s group %q: n %d value %v, want n %d value %v", what, p.Group, p.N, p.Value, w.n, *w.value(agg))
			}
		}
	}
	from, to := base, base+48*hourMS
	check("count by category", from, to, "category", "", "count")
	check("avg width by category", from, to, "category", "bounding_width", "avg")
	check("max dwell", from, to, "", "dwell_see", "max")
	check("sum dwell by face", from, to, "face", "dwell_see", "sum")

	// Aggregate, then delete everything older than 10 hours: whole-hour
	// queries must give the same answers from the aggregates.
	if err := s.AggregateEvents(now); err != nil {
		t.Fatal(err)
	}
	if err := s.RetainEvents(now, 10*time.Hour); err != nil {
		t.Fatal(err)
	}
	var left int
	s.r.QueryRow(`SELECT count(*) FROM events`).Scan(&left)
	if cut, _ := s.meta("events:cut"); cut%hourMS != 0 {
		t.Errorf("event cut %d is not on an hour", cut)
	}
	if left == 0 || left >= len(evs) {
		t.Fatalf("retention left %d of %d events", left, len(evs))
	}
	check("count by category after retention", from, to, "category", "", "count")
	check("avg width after retention", from, to, "category", "bounding_width", "avg")
	check("min width after retention", from, to, "", "bounding_width", "min")

	// Hourly buckets add up to the total.
	res, err := s.QueryEvents(context.Background(), EventQuery{Device: dev, From: from, To: to, Agg: "count", Bucket: hourMS})
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, p := range res.Points {
		total += p.N
	}
	if total != int64(len(evs)) || len(res.Points) != 48 || res.Partial {
		t.Errorf("hourly buckets: %d points totalling %d, want 48 totalling %d", len(res.Points), total, len(evs))
	}
	// A label filter on the deleted part cannot be answered: flagged.
	res, err = s.QueryEvents(context.Background(), EventQuery{Device: dev, From: from, To: to, Agg: "count", Filter: map[string]string{"face": "1"}})
	if err != nil || !res.Partial {
		t.Errorf("filter past retention: partial=%v err=%v", res.Partial, err)
	}

	// A late record (older than the aggregate watermark) patches its hour.
	late := Event{Mapping: m.ID, Device: "cam1", TS: base + 5*hourMS + 7, Labels: map[string]string{"category": "adult"}, Measures: map[string]float64{"dwell_see": 1}}
	writeEvs(t, s, []Event{late})
	evs = append(evs, late)
	if err := s.RetainEvents(now, 10*time.Hour); err != nil {
		t.Fatal(err)
	}
	check("count after late record", from, to, "category", "", "count")

	// Deleting the mapping removes its devices and records.
	if err := s.DeleteMapping(m.ID); err != nil {
		t.Fatal(err)
	}
	if ds, _ := s.Devices(context.Background(), nil); len(ds) != 0 {
		t.Errorf("devices left after delete: %v", ds)
	}
}

func TestMappedIngestAndAPI(t *testing.T) {
	s := openTest(t)
	base := time.Now().Add(-10 * time.Minute).UnixMilli()
	// The topic was flattened before it got a mapping (F7).
	write(t, s, []Reading{{base, "camera/events/data/imp/0/dwell_see", 1}, {base, "other/x", 2}})
	s.RecordSample("camera/events", []byte(camPayload), base)
	for _, u := range []string{"root:admin", "ann:user", "bob:user"} {
		n, r, _ := strings.Cut(u, ":")
		if err := s.CreateUser(n, r, n+" password", false); err != nil {
			t.Fatal(err)
		}
	}
	h := NewAPI(s, NewHub(), true)
	login := func(u string) *client {
		c := &client{t: t, h: h}
		c.want("POST", "/api/login", `{"user":"`+u+`","password":"`+u+` password"}`, 200)
		return c
	}
	admin, ann, bob := login("root"), login("ann"), login("bob")
	guest := &client{t: t, h: h}

	guest.want("GET", "/api/samples", "", 401)
	guest.want("GET", "/api/mappings", "", 401)
	rec := ann.want("GET", "/api/samples", "", 200)
	if !strings.Contains(rec.Body.String(), `"topic":"camera/events","ts":`) {
		t.Errorf("samples: %s", rec.Body)
	}
	ann.want("GET", "/api/sample?topic=camera/events", "", 200)
	ann.want("GET", "/api/sample?topic=nope", "", 404)

	spec, _ := json.Marshal(camMapping().Spec)
	body := `{"name":"camera","filter":"camera/events","spec":` + string(spec) + `,"topic":"camera/events"}`
	rec = ann.want("POST", "/api/mappings/preview", body, 200)
	var pv previewOut
	json.Unmarshal(rec.Body.Bytes(), &pv)
	if len(pv.Records) != 2 || !pv.Matches || len(pv.Devices) != 1 || pv.Devices[0] != "cam-01" {
		t.Errorf("preview %+v", pv)
	}
	ann.want("POST", "/api/mappings", `{"name":"x","filter":"a/#/b","spec":`+string(spec)+`}`, 400)
	rec = ann.want("POST", "/api/mappings", body, 201)
	var m Mapping
	json.Unmarshal(rec.Body.Bytes(), &m)
	if m.Owner != "ann" {
		t.Errorf("owner %q", m.Owner)
	}
	id := itoa(m.ID)
	bob.want("PUT", "/api/mappings/"+id, body, 403)
	bob.want("DELETE", "/api/mappings/"+id, "", 403)
	admin.want("PUT", "/api/mappings/"+id, body, 200)

	// Ingest of the mapped topic now yields records, not readings.
	mp := s.MappingFor("camera/events")
	if mp == nil {
		t.Fatal("mapping not active")
	}
	evs, _ := mp.Extract("camera/events", []byte(camPayload), time.Now().UnixMilli())
	writeEvs(t, s, evs)
	rec = ann.want("GET", "/api/devices", "", 200)
	var ds []Device
	json.Unmarshal(rec.Body.Bytes(), &ds)
	if len(ds) != 1 || ds[0].Key != "cam-01" {
		t.Fatalf("devices %s", rec.Body)
	}
	dev := itoa(ds[0].ID)
	rec = ann.want("GET", "/api/devices/"+dev+"/query?group=category&from=2026-12-08&to=now%2B1d", "", 200)
	if !strings.Contains(rec.Body.String(), `"group":"adult"`) {
		t.Errorf("query %s", rec.Body)
	}
	rec = ann.want("GET", "/api/devices/"+dev+"/records?from=2026-12-08&to=now%2B1d", "", 200)
	if !strings.Contains(rec.Body.String(), `"category":"unknown"`) {
		t.Errorf("records %s", rec.Body)
	}
	ann.want("GET", "/api/devices/"+dev+"/query?agg=median", "", 400)
	bob.want("PUT", "/api/devices/"+dev, `{"name":"front door"}`, 403)
	ann.want("PUT", "/api/devices/"+dev, `{"name":"front door"}`, 200)

	// Guests see a device only once it is on a public dashboard.
	guest.want("GET", "/api/devices/"+dev, "", 404)
	if rec = guest.want("GET", "/api/devices", "", 200); strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("guest device list %s", rec.Body)
	}
	ann.want("POST", "/api/dashboards", `{"name":"door","public":true,"charts":[{"type":"bar","device":`+dev+`,"group":"category"}]}`, 201)
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"type":"bar","device":`+dev+`}]}`, 400)
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"type":"table","topics":["a"]}]}`, 400)
	rec = guest.want("GET", "/api/devices/"+dev, "", 200)
	if !strings.Contains(rec.Body.String(), `"name":"front door"`) {
		t.Errorf("guest device %s", rec.Body)
	}
	guest.want("GET", "/api/devices/"+dev+"/query?group=category", "", 200)
	guest.want("POST", "/api/mappings/"+id+"/delete-old-series", "", 401)

	// Deleting the old flattened series leaves other topics alone.
	rec = ann.want("POST", "/api/mappings/"+id+"/delete-old-series", "", 200)
	if !strings.Contains(rec.Body.String(), `"deleted":1`) {
		t.Errorf("delete old series %s", rec.Body)
	}
	if _, ok := s.topicID("other/x"); !ok {
		t.Error("unrelated topic deleted")
	}
	ann.want("DELETE", "/api/mappings/"+id, "", 204)
	ann.want("GET", "/api/devices/"+dev, "", 404)
}

func TestTierScanIgnoresOtherMetaKeys(t *testing.T) {
	s := openTest(t)
	if _, err := s.w.Exec(`INSERT INTO meta(k, v) VALUES ('wm:events', 5)`); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyTiers(s.Tiers()); err != nil {
		t.Fatal(err)
	}
	if v, ok := s.meta("wm:events"); !ok || v != 5 {
		t.Errorf("unrelated meta key changed: %v %v", v, ok)
	}
}
