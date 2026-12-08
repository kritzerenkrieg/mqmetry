package main

import (
	"context"
	"encoding/json"
	"math"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// brute aggregates raw readings directly: the reference for every query.
func brute(rs []Reading, topic string, from, to int64) agg {
	var a agg
	for _, r := range rs {
		if r.Topic == topic && r.TS >= from && r.TS < to {
			a.merge(agg{n: 1, sum: r.Value, min: r.Value, max: r.Value, fts: r.TS, fv: r.Value, lts: r.TS, lv: r.Value})
		}
	}
	return a
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(b)) }

func sameStats(t *testing.T, what string, got Stats, want agg) {
	t.Helper()
	if got.Count != want.n {
		t.Fatalf("%s: count %d, want %d", what, got.Count, want.n)
	}
	if want.n == 0 {
		if got.Min != nil || got.First != nil {
			t.Fatalf("%s: empty range has values %+v", what, got)
		}
		return
	}
	if !near(got.Sum, want.sum) || *got.Min != want.min || *got.Max != want.max ||
		*got.First != want.fv || *got.FirstTS != want.fts || *got.Last != want.lv || *got.LastTS != want.lts {
		t.Fatalf("%s: got n=%d sum=%v min=%v max=%v first=%v@%d last=%v@%d\nwant %+v", what, got.Count, got.Sum,
			*got.Min, *got.Max, *got.First, *got.FirstTS, *got.Last, *got.LastTS, want)
	}
}

// randomReadings: irregular readings on two topics over a few hours,
// with duplicate timestamps and gaps.
func randomReadings(rng *rand.Rand, base int64, hours int) []Reading {
	var rs []Reading
	for ts := base; ts < base+int64(hours)*hourMS; ts += int64(rng.Intn(40_000)) {
		if rng.Intn(10) == 0 {
			ts += 7 * minuteMS // gap
		}
		topic := "a"
		if rng.Intn(3) == 0 {
			topic = "b"
		}
		rs = append(rs, Reading{ts, topic, float64(rng.Intn(2000)-1000) / 10})
	}
	return rs
}

func TestRangeStatsExact(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	s := openTest(t)
	if err := s.ApplyTiers([]Tier{{minuteMS, 0}, {10 * minuteMS, 0}, {hourMS, 0}}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	rs := randomReadings(rng, base, 6)
	write(t, s, rs)
	ctx := context.Background()
	id, _ := s.topicID("a")
	check := func(stage string) {
		for range 300 {
			from := base - hourMS + rng.Int63n(8*hourMS)
			to := from + 1 + rng.Int63n(5*hourMS)
			got, err := s.RangeStats(ctx, id, from, to)
			if err != nil {
				t.Fatal(err)
			}
			if got.Approximate {
				t.Fatalf("%s: approximate with all raw data kept", stage)
			}
			sameStats(t, stage, got, brute(rs, "a", from, to))
		}
	}
	check("before rollup")
	// Partly rolled up: tiers have different watermarks.
	if err := s.Rollup(time.UnixMilli(base + 3*hourMS + 25*minuteMS)); err != nil {
		t.Fatal(err)
	}
	check("partly rolled up")
	if err := s.Rollup(time.UnixMilli(base + 7*hourMS)); err != nil {
		t.Fatal(err)
	}
	check("rolled up")

	// Late readings, inside rolled-up buckets, change nothing about exactness.
	late := []Reading{{base + 90*minuteMS + 1, "a", 999}, {base + 90*minuteMS + 1, "a", -999}, {base + 5, "a", 3}}
	write(t, s, late)
	rs = append(rs, late...)
	check("after late readings")

	// Raw data deleted: whole-bucket answers, marked approximate.
	if err := s.Retention(time.UnixMilli(base+7*hourMS), 4*time.Hour); err != nil {
		t.Fatal(err)
	}
	cut := base + 3*hourMS
	// Start just after a reading, so the edge minute has data before from.
	var from int64
	for _, r := range rs {
		if r.Topic == "a" && r.TS >= base+7*minuteMS && r.TS%minuteMS < minuteMS-1 {
			from = r.TS + 1
			break
		}
	}
	to := base + 5*hourMS
	got, err := s.RangeStats(ctx, id, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Approximate {
		t.Fatalf("edge past raw retention not marked approximate")
	}
	sameStats(t, "past retention", got, brute(rs, "a", from/minuteMS*minuteMS, to))
	// A range inside kept raw data stays exact.
	got, _ = s.RangeStats(ctx, id, cut+12345, cut+2*hourMS+777)
	if got.Approximate {
		t.Fatalf("kept range marked approximate")
	}
	sameStats(t, "kept range", got, brute(rs, "a", cut+12345, cut+2*hourMS+777))
	// A range of whole buckets is exact even past retention.
	got, _ = s.RangeStats(ctx, id, base, base+2*hourMS)
	if got.Approximate {
		t.Fatalf("whole-bucket range marked approximate")
	}
	sameStats(t, "whole buckets", got, brute(rs, "a", base, base+2*hourMS))
}

func TestTierBucketsAndChanges(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	s := openTest(t)
	if err := s.ApplyTiers([]Tier{{minuteMS, 0}, {5 * minuteMS, 0}}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	rs := randomReadings(rng, base, 5)
	write(t, s, rs)
	if err := s.Rollup(time.UnixMilli(base + 6*hourMS)); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, _ := s.topicID("a")
	checkBuckets := func(stage string, ti int) {
		t.Helper()
		W := s.Tiers()[ti].Width
		pts, err := s.Bucketed(ctx, id, base, base+5*hourMS, ti)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		for b := base; b < base+5*hourMS; b += W {
			a := brute(rs, "a", b, b+W)
			if a.n == 0 {
				continue
			}
			if want >= len(pts) {
				t.Fatalf("%s %s: missing bucket %d", stage, fmtWidth(W), b)
			}
			p := pts[want]
			if p.TS != b || p.N != a.n || p.Min != a.min || p.Max != a.max || !near(p.Avg, a.sum/float64(a.n)) {
				t.Fatalf("%s %s bucket %d: %+v, want %+v", stage, fmtWidth(W), b, p, a)
			}
			want++
		}
		if want != len(pts) {
			t.Fatalf("%s %s: %d buckets, want %d", stage, fmtWidth(W), len(pts), want)
		}
	}
	checkBuckets("start", 0)
	checkBuckets("start", 1)

	// Remove 5m, add 1h: the 5m rows go, 1h is rebuilt from the 1m tier
	// even where raw data is gone.
	if err := s.Retention(time.UnixMilli(base+6*hourMS), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyTiers([]Tier{{minuteMS, 0}, {hourMS, 0}}); err != nil {
		t.Fatal(err)
	}
	var n int
	s.r.QueryRow(`SELECT count(*) FROM rollups WHERE tier=?`, 5*minuteMS).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows of the removed tier left", n)
	}
	if err := s.Rollup(time.UnixMilli(base + 6*hourMS)); err != nil {
		t.Fatal(err)
	}
	checkBuckets("rebuilt", 1)
	// 5:59:55 is the last closed moment: hour 5 is not closed yet.
	if wm, _ := s.meta(wmKey(hourMS)); wm != base+5*hourMS {
		t.Fatalf("1h watermark +%dm", (wm-base)/minuteMS)
	}

	// Tier retention never deletes what the next tier has not rolled up.
	if err := s.ApplyTiers([]Tier{{minuteMS, time.Minute}, {hourMS, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Retention(time.UnixMilli(base+10*hourMS), time.Hour); err != nil {
		t.Fatal(err)
	}
	var oldest int64
	s.r.QueryRow(`SELECT min(ts) FROM rollups WHERE tier=?`, minuteMS).Scan(&oldest)
	if oldest != 0 {
		t.Fatalf("1m rows left at +%dm, want all rolled-up ones gone", (oldest-base)/minuteMS)
	}
	checkBuckets("after 1m retention", 1)
}

func TestAutoRes(t *testing.T) {
	ts := []Tier{{minuteMS, 0}, {hourMS, 0}, {24 * hourMS, 0}}
	for span, want := range map[int64]int{
		30 * minuteMS: -1, hourMS: -1, 2 * hourMS: 0, 48 * hourMS: 0, 50 * hourMS: 0, 51 * hourMS: 1,
		100 * 24 * hourMS: 1, 200 * 24 * hourMS: 2, 100 * 365 * 24 * hourMS: 2,
	} {
		if got := autoRes(span, ts); got != want {
			t.Errorf("autoRes(%dh) = %d, want %d", span/hourMS, got, want)
		}
	}
	if autoRes(48*hourMS, nil) != -1 {
		t.Errorf("no tiers must mean raw")
	}
}

func TestCheckTiers(t *testing.T) {
	for _, c := range []struct {
		ts []Tier
		ok bool
	}{
		{[]Tier{{hourMS, 0}, {minuteMS, 0}}, true},
		{[]Tier{{minuteMS, 0}, {90 * 1000, 0}}, false},
		{[]Tier{{minuteMS, 0}, {minuteMS, 0}}, false},
		{[]Tier{{500, 0}}, false},
		{nil, true},
	} {
		if _, err := checkTiers(c.ts); (err == nil) != c.ok {
			t.Errorf("checkTiers(%v): %v", c.ts, err)
		}
	}
	for s, want := range map[string]int64{"1m": minuteMS, "1h": hourMS, "1d": 24 * hourMS, "90s": 90_000, "1h30m": 90 * minuteMS} {
		if got, err := parseWidth(s); err != nil || got != want {
			t.Errorf("parseWidth(%q) = %d, %v", s, got, err)
		}
		if s != "1h30m" && fmtWidth(want) != s {
			t.Errorf("fmtWidth(%d) = %q", want, fmtWidth(want))
		}
	}
}

func TestConfigCommands(t *testing.T) {
	db := filepath.Join(t.TempDir(), "c.db")
	run := func(args ...string) error { return runConfigCmd(db, args) }
	mustFail := func(args ...string) {
		t.Helper()
		if err := run(args...); err == nil {
			t.Fatalf("config %v: no error", args)
		}
	}
	for _, args := range [][]string{
		{"set", "broker", "tcp://broker.example:1883"},
		{"set", "max_topics", "65536"},
		{"set", "retain_raw", "30d"},
		{"set", "client_id", "fixed-id"},
		{"add", "subscribe", "sensors/#"},
		{"remove", "subscribe", "#"},
		{"add", "exclude", "noise/+/debug"},
		{"add", "timestamp-field", "sensors/#", "timestamp_ms"},
		{"add", "tier", "1d"},
		{"add", "tier", "1m", "90d"},
		{"set", "listen", ":9000"},
		{"unset", "listen"},
	} {
		if err := run(args...); err != nil {
			t.Fatalf("config %v: %v", args, err)
		}
	}
	mustFail("set", "max_topics", "65537")
	mustFail("set", "max_topics", "0")
	mustFail("set", "broker", "tcp://user:pw@host:1883")
	mustFail("set", "broker", "localhost")
	mustFail("set", "nope", "1")
	mustFail("set", "retain_raw", "soon")
	mustFail("add", "tier", "90m") // not a multiple of 1h... is a multiple of 1m but 1h is not a multiple of 90m
	mustFail("add", "subscribe", "a/#/b")
	mustFail("remove", "exclude", "never/added")
	mustFail("remove", "tier", "5m")

	s, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var c Config
	if err := s.LoadSettings(&c); err != nil {
		t.Fatal(err)
	}
	if c.Broker != "tcp://broker.example:1883" || c.MaxTopics != 65536 || c.RetainRaw != 30*24*time.Hour ||
		c.ClientID != "fixed-id" || c.Listen != "127.0.0.1:8090" || c.FlushRows != 1000 {
		t.Fatalf("settings: %+v", c)
	}
	if strings.Join(c.Subscribe, ",") != "sensors/#" || strings.Join(c.Exclude, ",") != "homeassistant/#,$SYS/#,noise/+/debug" {
		t.Fatalf("lists: %v %v", c.Subscribe, c.Exclude)
	}
	if len(c.Tiers) != 3 || c.Tiers[0].Keep != 90*24*time.Hour || c.Tiers[2].Width != 24*hourMS {
		t.Fatalf("tiers: %+v", c.Tiers)
	}
	if got := strings.Join(c.TSKeys("sensors/x/pos"), ","); got != "timestamp_ms,ts,timestamp,time" {
		t.Fatalf("TSKeys(sensors) = %s", got)
	}
	if got := strings.Join(c.TSKeys("other"), ","); got != "ts,timestamp,time" {
		t.Fatalf("TSKeys(other) = %s", got)
	}
	// Reopening does not re-add the default lists.
	s2, _ := OpenStore(db)
	var c2 Config
	s2.LoadSettings(&c2)
	s2.Close()
	if strings.Join(c2.Subscribe, ",") != "sensors/#" {
		t.Fatalf("defaults re-seeded: %v", c2.Subscribe)
	}
}

func TestPerTopicTimestampField(t *testing.T) {
	c := Config{TSFields: []TSField{{"sensors/#", "timestamp_ms"}}}
	recv := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).UnixMilli()
	want := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC).UnixMilli()
	rs, err := ParsePayload("sensors/x", []byte(`{"timestamp_ms": 1796724000000, "pos": 3}`), recv, c.TSKeys("sensors/x"))
	if err != nil || len(rs) != 1 || rs[0].TS != want || rs[0].Topic != "sensors/x/pos" {
		t.Fatalf("configured field: %+v %v", rs, err)
	}
	// Elsewhere the key is just a value.
	rs, _ = ParsePayload("other", []byte(`{"timestamp_ms": 1796724000000, "pos": 3}`), recv, c.TSKeys("other"))
	if len(rs) != 2 || rs[0].TS != recv {
		t.Fatalf("unconfigured topic: %+v", rs)
	}
}

func TestStatsAndResAPI(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	base := now.Add(-3 * time.Hour).UnixMilli()
	var rs []Reading
	for i := range int64(180) {
		rs = append(rs, Reading{base + i*minuteMS, "a", float64(i)})
	}
	write(t, s, rs)
	s.Rollup(now)
	c := &client{t: t, h: NewAPI(s, NewHub(), false)}
	var st struct {
		Stats []struct {
			Topic string
			Stats
		}
	}
	json.Unmarshal(c.want("GET", "/api/stats?topic=a&topic=missing&from="+itoa(base)+"&to="+itoa(base+60*minuteMS), "", 200).Body.Bytes(), &st)
	if len(st.Stats) != 2 || st.Stats[0].Count != 60 || *st.Stats[0].Avg != 29.5 || *st.Stats[0].First != 0 || *st.Stats[0].Last != 59 ||
		st.Stats[1].Count != 0 || st.Stats[1].Avg != nil {
		t.Fatalf("stats: %+v", st)
	}
	var h struct{ Res string }
	json.Unmarshal(c.want("GET", "/api/history?topic=a&from=-3h", "", 200).Body.Bytes(), &h)
	if h.Res != "1m" {
		t.Fatalf("auto res for 3h = %q", h.Res)
	}
	json.Unmarshal(c.want("GET", "/api/history?topic=a&from=-3h&res=1h", "", 200).Body.Bytes(), &h)
	if h.Res != "1h" {
		t.Fatalf("res=1h -> %q", h.Res)
	}
	c.want("GET", "/api/history?topic=a&res=5m", "", 400)
}
