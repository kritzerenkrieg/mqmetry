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
		func(m *Mapping) { m.Spec.DeviceLevel = 2 },                                     // both a field and a level
		func(m *Mapping) { m.Spec.Device, m.Spec.DeviceLevel = "", 3 },                  // camera/events has 2 levels
		func(m *Mapping) { m.Filter, m.Spec.Device, m.Spec.DeviceLevel = "a/#", "", 3 }, // under #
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

// A made-up heartbeat on the same topic as camPayload: no records.
const camHeartbeat = `{"action": "device_info", "data": {"id": "cam-01", "device_info": {"app_version": "1.0", "os": "linux"}, "timestamp": "2026-12-08 15:05:00"}}`

func TestSamplesPerShapeSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.RecordSample("a/b", []byte(camPayload), 1)
	s.RecordSample("a/b", []byte(camHeartbeat), 2)
	// Same shape, other values: replaces the first, does not add a third.
	other := strings.ReplaceAll(camPayload, `"adult"`, `"child"`)
	s.RecordSample("a/b", []byte(other), 3)
	s.RecordSample("c", []byte("42"), 4)
	for i := 0; i < 10; i++ { // more shapes than kept: oldest dropped
		s.RecordSample("d", []byte(fmt.Sprintf(`{"k%d": 1}`, i)), int64(10+i))
	}
	if err := s.FlushSamples(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exs := s.Examples("a/b")
	if len(exs) != 2 || exs[0].TS != 3 || string(exs[0].Payload) != other || string(exs[1].Payload) != camHeartbeat {
		t.Fatalf("examples after restart: %d %+v", len(exs), exs)
	}
	if d := s.Examples("d"); len(d) != maxShapesPerTopic || d[0].TS != 19 {
		t.Errorf("d keeps %d shapes, newest ts %d", len(d), d[0].TS)
	}
	var rows int
	s.r.QueryRow(`SELECT count(*) FROM payload_samples WHERE topic='d'`).Scan(&rows)
	if rows != maxShapesPerTopic {
		t.Errorf("table keeps %d shapes of d", rows)
	}
	got := map[string]SampleInfo{}
	for _, si := range s.Samples() {
		got[si.Topic] = si
	}
	if !got["a/b"].Structured || got["a/b"].Shapes != 2 || got["a/b"].TS != 3 || got["c"].Structured {
		t.Errorf("sample infos %+v", got)
	}
}

func TestHeartbeatMarksDeviceSeen(t *testing.T) {
	s := openTest(t)
	m := camMapping()
	if err := s.SaveMapping(m, Ident{Role: roleAdmin}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour).UnixMilli()
	past := strings.ReplaceAll(camPayload, "2026-12-08 15:04", "2026-01-01 10:00") // records older than the heartbeat
	evs, _ := m.Extract("camera/events", []byte(past), t0)
	writeEvs(t, s, evs)
	recv := time.Now().UnixMilli()
	hb, _ := m.Extract("camera/events", []byte(camHeartbeat), recv)
	if len(hb) != 1 || !hb[0].Touch || hb[0].Device != "cam-01" || hb[0].TS != recv {
		t.Fatalf("heartbeat events %+v", hb)
	}
	writeEvs(t, s, hb)
	ds, err := s.Devices(context.Background(), nil)
	if err != nil || len(ds) != 1 {
		t.Fatalf("devices %+v %v", ds, err)
	}
	if ds[0].LastSeen != recv || !ds[0].Online {
		t.Errorf("last seen %d online %v, want %d true", ds[0].LastSeen, ds[0].Online, recv)
	}
	var n int
	s.r.QueryRow(`SELECT count(*) FROM events`).Scan(&n)
	if n != 2 {
		t.Errorf("%d records stored, want 2 (the heartbeat is not a record)", n)
	}
	// A heartbeat without the device field says nothing.
	if none, _ := m.Extract("camera/events", []byte(`{"action":"ping"}`), recv); len(none) != 0 {
		t.Errorf("ping events %+v", none)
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
	if !strings.Contains(rec.Body.String(), `"topic":"camera/events","mappings":[]`) || !strings.Contains(rec.Body.String(), `"shapes":1,"structured":true`) {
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
	mp, _ := s.MappingForMessage("camera/events", []byte(camPayload))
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

func TestDeviceOfflineAfter(t *testing.T) {
	s := openTest(t)
	m := camMapping()
	m.Spec.OfflineAfter = 3600
	if err := s.SaveMapping(m, Ident{Role: roleAdmin}); err != nil {
		t.Fatal(err)
	}
	// Last heard from 20 minutes ago.
	hb, _ := m.Extract("camera/events", []byte(camHeartbeat), time.Now().Add(-20*time.Minute).UnixMilli())
	writeEvs(t, s, hb)
	ctx := context.Background()
	ds, _ := s.Devices(ctx, nil)
	if len(ds) != 1 || !ds[0].Online || ds[0].OfflineAfter != 3600 || ds[0].OfflineOwn {
		t.Fatalf("with the mapping default: %+v", ds)
	}
	id := ds[0].ID
	if err := s.SetDeviceOffline(id, 600); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Device(ctx, id); d.Online || d.OfflineAfter != 600 || !d.OfflineOwn {
		t.Errorf("with its own 10 minutes: online %v after %d own %v", d.Online, d.OfflineAfter, d.OfflineOwn)
	}
	if err := s.SetDeviceOffline(id, 5); err == nil {
		t.Error("accepted 5 seconds")
	}
	if err := s.SetDeviceOffline(id, 0); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.Device(ctx, id); !d.Online || d.OfflineAfter != 3600 || d.OfflineOwn {
		t.Errorf("back to the default: %+v", d)
	}

	// Over the API: the mapping's creator or an admin, null resets.
	for _, u := range []string{"ann:user", "bob:user"} {
		n, r, _ := strings.Cut(u, ":")
		if err := s.CreateUser(n, r, n+" password", false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.w.Exec(`UPDATE mappings SET owner=(SELECT id FROM users WHERE name='ann')`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadMappings(); err != nil {
		t.Fatal(err)
	}
	h := NewAPI(s, NewHub(), true)
	login := func(u string) *client {
		c := &client{t: t, h: h}
		c.want("POST", "/api/login", `{"user":"`+u+`","password":"`+u+` password"}`, 200)
		return c
	}
	ann, bob := login("ann"), login("bob")
	path := "/api/devices/" + itoa(id)
	bob.want("PUT", path, `{"offline_after":120}`, 403)
	rec := ann.want("PUT", path, `{"offline_after":120}`, 200)
	if !strings.Contains(rec.Body.String(), `"offline_after":120,"offline_after_own":true`) {
		t.Errorf("set: %s", rec.Body)
	}
	ann.want("PUT", path, `{"offline_after":"soon"}`, 400)
	ann.want("PUT", path, `{"offline_after":1}`, 400)
	ann.want("PUT", path, `{}`, 400)
	rec = ann.want("PUT", path, `{"offline_after":null,"name":"door"}`, 200)
	if !strings.Contains(rec.Body.String(), `"offline_after":3600,"offline_after_own":false`) || !strings.Contains(rec.Body.String(), `"name":"door"`) {
		t.Errorf("reset: %s", rec.Body)
	}
}

func TestDevicesTableUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// A devices table as the first version made it, with one device.
	for _, q := range []string{
		`DROP TABLE devices`,
		`CREATE TABLE devices (id INTEGER PRIMARY KEY, mapping INTEGER NOT NULL, key TEXT NOT NULL, name TEXT NOT NULL,
			first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL, UNIQUE (mapping, key))`,
		`INSERT INTO devices VALUES (1, 1, 'cam-01', 'cam-01', 1, 2)`,
	} {
		if _, err := s.w.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetDeviceOffline(1, 60); err != nil {
		t.Fatalf("after upgrade: %v", err)
	}
	if d, err := s.Device(context.Background(), 1); err != nil || d.OfflineAfter != 60 || d.Key != "cam-01" {
		t.Errorf("device after upgrade: %+v %v", d, err)
	}
}

// Two device types on one topic, told apart by a field (F10).
func TestDeviceTypesOnOneTopic(t *testing.T) {
	s := openTest(t)
	cam := camMapping()
	cam.Spec.When = []Condition{{Path: "action", Equals: []string{"send_data", "device_info"}}}
	counter := &Mapping{Name: "counter", Filter: "camera/events", Spec: MapSpec{
		Device: "data.id", Measures: []string{"data.count"},
		When: []Condition{{Path: "data.count"}}, // present at all
	}}
	other := &Mapping{Name: "anything", Filter: "camera/#", Spec: MapSpec{Labels: []string{"action"}}}
	for _, m := range []*Mapping{other, cam, counter} { // catch-all saved first
		if err := s.SaveMapping(m, Ident{Role: roleAdmin}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ payload, want string }{
		{camPayload, "camera"},
		{`{"action":"tick","data":{"id":"c-7","count":12}}`, "counter"},
		{camHeartbeat, "camera"},                              // one of the camera's two actions
		{`{"action":"reboot","data":{"id":"x"}}`, "anything"}, // no condition holds: the catch-all
		{`not json`, ""},
	} {
		m, claimed := s.MappingForMessage("camera/events", []byte(c.payload))
		got := ""
		if m != nil {
			got = m.Name
		}
		if got != c.want || !claimed {
			t.Errorf("%.30s: type %q claimed %v, want %q", c.payload, got, claimed, c.want)
		}
	}
	if _, claimed := s.MappingForMessage("elsewhere", []byte(camPayload)); claimed {
		t.Error("a topic without device types was claimed")
	}
	bad := camMapping()
	bad.Spec.When = []Condition{{Path: "data.imp[].category", Equals: []string{"adult"}}}
	if err := bad.validate(); err == nil {
		t.Error("accepted a condition inside the records list")
	}

	// The preview says which type a message reaches.
	s.RecordSample("camera/events", []byte(camHeartbeat), 1)
	s.RecordSample("camera/events", []byte(camPayload), 2) // newest: example 0
	h := NewAPI(s, NewHub(), false)
	c := &client{t: t, h: h}
	spec, _ := json.Marshal(cam.Spec)
	var pv previewOut
	json.Unmarshal(c.want("POST", "/api/mappings/preview", `{"id":`+itoa(cam.ID)+`,"name":"camera","filter":"camera/events","topic":"camera/events","example":0,"spec":`+string(spec)+`}`, 200).Body.Bytes(), &pv)
	if !pv.Accepts || pv.Taken != "" || len(pv.Records) != 2 {
		t.Errorf("camera on its own message: %+v", pv)
	}
	json.Unmarshal(c.want("POST", "/api/mappings/preview", `{"id":`+itoa(cam.ID)+`,"name":"camera","filter":"camera/events","topic":"camera/events","example":1,"spec":`+string(spec)+`}`, 200).Body.Bytes(), &pv)
	if !pv.Accepts || len(pv.Records) != 0 || len(pv.Devices) != 1 {
		t.Errorf("camera on its heartbeat: %+v", pv)
	}
	ospec, _ := json.Marshal(other.Spec)
	json.Unmarshal(c.want("POST", "/api/mappings/preview", `{"id":`+itoa(other.ID)+`,"name":"anything","filter":"camera/#","topic":"camera/events","example":0,"spec":`+string(ospec)+`}`, 200).Body.Bytes(), &pv)
	if !pv.Accepts || pv.Taken != "camera" {
		t.Errorf("catch-all on the camera message: %+v", pv)
	}
	rec := c.want("GET", "/api/samples", "", 200)
	if !strings.Contains(rec.Body.String(), `"mappings":[`+itoa(cam.ID)+`,`+itoa(counter.ID)+`,`+itoa(other.ID)+`]`) {
		t.Errorf("samples list device types in try order: %s", rec.Body)
	}
}

func TestDeviceLocationAndQuery(t *testing.T) {
	s := openTest(t)
	admin := Ident{Role: roleAdmin}
	thermo := &Mapping{Name: "thermo", Filter: "site/thermo", Spec: MapSpec{Device: "id", Location: "site", Measures: []string{"temp"}, OfflineAfter: 300}}
	door := &Mapping{Name: "door", Filter: "site/door", Spec: MapSpec{Device: "id", Labels: []string{"state"}}}
	for _, m := range []*Mapping{thermo, door} {
		if err := s.SaveMapping(m, admin); err != nil {
			t.Fatal(err)
		}
	}
	bad := &Mapping{Name: "bad", Filter: "x", Spec: MapSpec{Device: "id", Location: "id", Measures: []string{"temp"}}}
	if err := s.SaveMapping(bad, admin); err == nil {
		t.Error("accepted one field as both device and location")
	}
	now := time.Now()
	msg := func(m *Mapping, topic, payload string, at time.Time) {
		evs, err := m.Extract(topic, []byte(payload), at.UnixMilli())
		if err != nil || len(evs) != 1 {
			t.Fatalf("extract %s: %v %v", payload, evs, err)
		}
		writeEvs(t, s, evs)
	}
	msg(thermo, "site/thermo", `{"id":"t-1","site":"Hall A","temp":20}`, now.Add(-time.Minute))
	msg(thermo, "site/thermo", `{"id":"t-2","site":"Hall B","temp":21}`, now.Add(-30*time.Minute))
	msg(thermo, "site/thermo", `{"id":"t-2","temp":22}`, now.Add(-20*time.Minute)) // no site: keeps Hall B
	msg(door, "site/door", `{"id":"d-1","state":"open"}`, now)

	h := NewAPI(s, NewHub(), true)
	if err := s.CreateUser("ann", "admin", "ann password", false); err != nil {
		t.Fatal(err)
	}
	ann := &client{t: t, h: h}
	ann.want("POST", "/api/login", `{"user":"ann","password":"ann password"}`, 200)
	guest := &client{t: t, h: h}
	names := func(c *client, q string) string {
		rec := c.want("GET", "/api/devices"+q, "", 200)
		var ds []Device
		json.Unmarshal(rec.Body.Bytes(), &ds)
		var out []string
		for _, d := range ds {
			out = append(out, d.Key+"@"+d.Location)
		}
		return strings.Join(out, " ")
	}
	if got := names(ann, ""); got != "d-1@ t-1@Hall A t-2@Hall B" {
		t.Fatalf("all devices: %q", got)
	}
	var t2 string
	{
		rec := ann.want("GET", "/api/devices?location=hall%20b", "", 200)
		var ds []Device
		json.Unmarshal(rec.Body.Bytes(), &ds)
		if len(ds) != 1 || ds[0].LocationOwn || ds[0].LocationPayload != "Hall B" {
			t.Fatalf("by location: %s", rec.Body)
		}
		t2 = itoa(ds[0].ID)
	}
	// Set by hand, it wins over the messages; cleared, the messages show
	// again. Only a location some device's messages report may be set (G5).
	ann.want("PUT", "/api/devices/"+t2, `{"location":"Yard"}`, 400)
	ann.want("PUT", "/api/devices/"+t2, `{"location":"Hall A"}`, 200)
	msg(thermo, "site/thermo", `{"id":"t-2","site":"Hall C","temp":22}`, now.Add(-15*time.Minute))
	for q, want := range map[string]string{
		"?status=online":            "d-1@ t-1@Hall A",
		"?status=offline":           "t-2@Hall A",
		"?mapping=" + itoa(door.ID): "d-1@",
		"?location=hall%20a":        "t-1@Hall A t-2@Hall A",
		"?location=Hall":            "",
		"?location=-":               "d-1@",
		"?location=hall%20a&mapping=" + itoa(door.ID): "",
		"?status=online&location=Hall%20A":            "t-1@Hall A",
	} {
		if got := names(ann, q); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
	ann.want("GET", "/api/devices?status=asleep", "", 400)
	ann.want("GET", "/api/devices?mapping=x", "", 400)
	ann.want("PUT", "/api/devices/"+t2, `{"location":null}`, 200)
	if got := names(ann, "?location=hall%20c"); got != "t-2@Hall C" {
		t.Errorf("after clearing: %q", got)
	}

	// Guests see what a public device-list widget can show, whatever its
	// status filter: here every thermometer, never the door.
	if got := names(guest, ""); got != "" {
		t.Errorf("guest before: %q", got)
	}
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"type":"devices","device":1}]}`, 400)
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"type":"devices","status":"asleep"}]}`, 400)
	ann.want("POST", "/api/dashboards", `{"name":"bad","charts":[{"topics":["a"],"location":"x"}]}`, 400)
	ann.want("POST", "/api/dashboards", `{"name":"halls","public":true,"charts":[{"type":"devices","status":"offline","mapping":`+itoa(thermo.ID)+`}]}`, 201)
	if got := names(guest, ""); got != "t-1@Hall A t-2@Hall C" {
		t.Errorf("guest: %q", got)
	}
	if got := names(guest, "?status=offline"); got != "t-2@Hall C" {
		t.Errorf("guest offline: %q", got)
	}
	ann.want("GET", "/api/devices/"+t2, "", 200)
	if ds, _ := s.Devices(context.Background(), nil); len(ds) == 3 {
		guest.want("GET", "/api/devices/"+itoa(ds[0].ID), "", 404) // d-1, the door
	}
}

// Ids in the topic, and a type with nothing to chart (H1, H3).
func TestDeviceIdFromTopicLevel(t *testing.T) {
	s := openTest(t)
	admin := Ident{Role: roleAdmin}
	// Gateways and sensors share the filter; the payload tells them apart.
	sensor := &Mapping{Name: "sensor", Filter: "hub/data/+", Spec: MapSpec{DeviceLevel: 3, Time: "timestamp",
		When: []Condition{{Path: "data"}}}}
	gw := &Mapping{Name: "gateway", Filter: "hub/data/+", Spec: MapSpec{DeviceLevel: 3, Labels: []string{"fw_version"},
		When: []Condition{{Path: "nodes"}}}}
	plain := &Mapping{Name: "state", Filter: "sensors/+/state", Spec: MapSpec{DeviceLevel: 2, Measures: []string{"battery"}}}
	for _, m := range []*Mapping{sensor, gw, plain} {
		if err := s.SaveMapping(m, admin); err != nil {
			t.Fatalf("%s: %v", m.Name, err)
		}
	}
	now := time.Now()
	ts := now.Add(-time.Minute).UTC().Format("2006-01-02T15:04:05-0700")
	for _, msg := range []struct{ topic, payload string }{
		{"hub/data/GW1_sensor_AB12", `{"timestamp":"` + ts + `","data":"00FF00FF"}`},
		{"hub/data/GW1_gateway_GW1", `{"timestamp":"` + ts + `","fw_version":"v2.0.0","nodes":["AB12"]}`},
		{"sensors/A1B2C3/state", `{"battery":100}`},
		{"sensors/A1B2C3/state", `{"battery":99}`},
	} {
		mp, _ := s.MappingForMessage(msg.topic, []byte(msg.payload))
		if mp == nil {
			t.Fatalf("no type for %s", msg.topic)
		}
		evs, err := mp.Extract(msg.topic, []byte(msg.payload), now.UnixMilli())
		if err != nil || len(evs) != 1 {
			t.Fatalf("%s: %v %v", msg.topic, evs, err)
		}
		writeEvs(t, s, evs)
	}
	ds, _ := s.Devices(context.Background(), nil)
	got := map[string]string{}
	for _, d := range ds {
		got[d.Key] = d.MappingName
	}
	want := map[string]string{"GW1_sensor_AB12": "sensor", "GW1_gateway_GW1": "gateway", "A1B2C3": "state"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("devices %v, want %v", got, want)
	}
	for _, d := range ds {
		if d.Key == "GW1_sensor_AB12" && (!d.Online || d.PerMinute == 0) {
			t.Errorf("status-only sensor: %+v", d)
		}
	}
	// A topic too short for the level names no device.
	if evs, _ := plain.Extract("ha", []byte(`{"battery":1}`), now.UnixMilli()); len(evs) != 0 {
		t.Errorf("short topic gave %v", evs)
	}
}

// Device types that could never get a message are refused, and the
// samples say which type takes each topic's messages (H5).
func TestNoOrphanDeviceTypes(t *testing.T) {
	s := openTest(t)
	s.RecordSample("hub/A1/state", []byte(`{"battery":1,"seen":"x"}`), time.Now().UnixMilli())
	h := NewAPI(s, NewHub(), false)
	c := &client{t: t, h: h}
	spec := `{"device_level":2,"measures":["battery"]}`
	// + is one level: hub/+ cannot match hub/A1/state.
	c.want("POST", "/api/mappings", `{"name":"a","filter":"hub/+","topic":"hub/A1/state","spec":`+spec+`}`, 400)
	rec := c.want("POST", "/api/mappings", `{"name":"a","filter":"hub/+/state","topic":"hub/A1/state","spec":`+spec+`}`, 201)
	var first Mapping
	json.Unmarshal(rec.Body.Bytes(), &first)
	// A copy of its filter and conditions would take nothing.
	c.want("POST", "/api/mappings", `{"name":"b","filter":"hub/+/state","topic":"hub/A1/state","spec":`+spec+`}`, 400)
	// With a condition it is a different type: tried first, it takes the message.
	rec = c.want("POST", "/api/mappings", `{"name":"b","filter":"hub/+/state","topic":"hub/A1/state","spec":{"device_level":2,"measures":["battery"],"when":[{"path":"seen"}]}}`, 201)
	var second Mapping
	json.Unmarshal(rec.Body.Bytes(), &second)
	// Editing the first keeps working.
	c.want("PUT", "/api/mappings/"+itoa(first.ID), `{"name":"a2","filter":"hub/+/state","topic":"hub/A1/state","spec":`+spec+`}`, 200)
	for _, si := range s.Samples() {
		if si.Topic == "hub/A1/state" && (fmt.Sprint(si.Mappings) != fmt.Sprint([]int64{second.ID, first.ID}) || fmt.Sprint(si.Takers) != fmt.Sprint([]int64{second.ID})) {
			t.Errorf("mappings %v takers %v", si.Mappings, si.Takers)
		}
	}
}
