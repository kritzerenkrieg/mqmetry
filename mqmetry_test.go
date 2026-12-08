package main

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestParsePayload(t *testing.T) {
	cases := []struct {
		topic, payload string
		want           map[string]float64
	}{
		{"a/pos", "100", map[string]float64{"a/pos": 100}},
		{"a/pos", " -3.5e2 ", map[string]float64{"a/pos": -350}},
		{"a/state", "stopped", nil},
		{"a/link", "ON", nil},
		{"a/x", "NaN", nil},
		{"dev/state", `{"value": "4"}`, map[string]float64{"dev/state/value": 4}},
		{"m/attr", `{"state":"idle","pct":null,"homed":false,"limit_b":true,"n":{"t":21.5}}`,
			map[string]float64{"m/attr/homed": 0, "m/attr/limit_b": 1, "m/attr/n/t": 21.5}},
		{"arr", `[1, "x", 2]`, map[string]float64{"arr/0": 1, "arr/2": 2}},
		{"bad", `{"a":`, nil},
	}
	for _, c := range cases {
		got := map[string]float64{}
		rs, _ := ParsePayload(c.topic, []byte(c.payload), 1, DefaultTSKeys)
		for _, r := range rs {
			got[r.Topic] = r.Value
		}
		if len(got) != len(c.want) {
			t.Errorf("%s %q: got %v want %v", c.topic, c.payload, got, c.want)
			continue
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("%s %q: %s=%v want %v", c.topic, c.payload, k, got[k], v)
			}
		}
	}
}

func TestTopicMatches(t *testing.T) {
	for _, c := range []struct {
		f, t string
		ok   bool
	}{
		{"#", "a/b", true}, {"a/#", "a", true}, {"a/#", "a/b/c", true}, {"a/+", "a/b", true},
		{"a/+", "a/b/c", false}, {"a/b", "a/b", true}, {"a/b", "a/c", false},
		{"homeassistant/#", "homeassistant/sensor/x/config", true}, {"homeassistant/#", "iot/x", false},
	} {
		if got := topicMatches(c.f, c.t); got != c.ok {
			t.Errorf("topicMatches(%q,%q)=%v", c.f, c.t, got)
		}
	}
}

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// write runs readings through the real writer and waits for the final flush.
func write(t *testing.T, s *Store, rs []Reading) {
	t.Helper()
	w := NewWriter(s, time.Hour, 1_000_000, 100, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	for _, r := range rs {
		w.In() <- r
	}
	cancel() // drain-on-shutdown path must commit everything queued
	<-done
}

func TestWriterRollupHistory(t *testing.T) {
	s := openTest(t)
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	var rs []Reading
	// 3 hours, one reading every 10s, value = minute index.
	for i := int64(0); i < 3*360; i++ {
		ts := base + i*10_000
		rs = append(rs, Reading{ts, "a/v", float64(i / 6)})
	}
	rs = append(rs, Reading{base, "b/v", 7})
	write(t, s, rs)

	var n int
	s.r.QueryRow(`SELECT count(*) FROM readings`).Scan(&n)
	if n != len(rs) {
		t.Fatalf("stored %d readings, want %d (data loss)", n, len(rs))
	}
	tops := s.Topics()
	if len(tops) != 2 || tops[0].Name != "a/v" || tops[0].LastValue != 179 {
		t.Fatalf("topics = %+v", tops)
	}

	id, _ := s.topicID("a/v")
	ctx := context.Background()
	end := base + 3*hourMS

	// Before any rollup, bucketed queries fall back to raw data.
	pre, err := s.Bucketed(ctx, id, base, end, 0)
	if err != nil || len(pre) != 180 {
		t.Fatalf("pre-rollup 1m: %d points, %v", len(pre), err)
	}

	// Roll up as if it were 2h30m in: 1m up to 12:30, 1h up to 12:00.
	if err := s.Rollup(time.UnixMilli(base + 150*minuteMS + 10_000)); err != nil {
		t.Fatal(err)
	}
	wm1m, _ := s.meta(wmKey(minuteMS))
	wm1h, _ := s.meta(wmKey(hourMS))
	if wm1m != base+150*minuteMS || wm1h != base+2*hourMS {
		t.Fatalf("watermarks 1m=%d 1h=%d", (wm1m-base)/minuteMS, (wm1h-base)/minuteMS)
	}

	// 1m: rollup part + on-the-fly tail must equal the pre-rollup answer.
	post, err := s.Bucketed(ctx, id, base, end, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(post) != len(pre) {
		t.Fatalf("1m after rollup: %d points, want %d", len(post), len(pre))
	}
	for i := range pre {
		if pre[i] != post[i] {
			t.Fatalf("1m point %d differs: %+v vs %+v", i, pre[i], post[i])
		}
	}

	// 1h: hours 10 and 11 from the 1h tier, 12 from 1m (12:00-12:30) + raw.
	hours, err := s.Bucketed(ctx, id, base, end, 1)
	if err != nil || len(hours) != 3 {
		t.Fatalf("1h: %v %v", hours, err)
	}
	for h, p := range hours {
		wantAvg := float64(h*60) + 29.5
		if p.N != 360 || p.Avg != wantAvg || p.Min != float64(h*60) || p.Max != float64(h*60+59) {
			t.Fatalf("hour %d = %+v, want avg %v", h, p, wantAvg)
		}
	}

	// Retention: raw kept 1h means raw before 11:30 goes, but never past wm_1m.
	if err := s.Retention(time.UnixMilli(base+150*minuteMS), time.Hour); err != nil {
		t.Fatal(err)
	}
	var oldest int64
	s.r.QueryRow(`SELECT min(ts) FROM readings`).Scan(&oldest)
	if oldest != base+90*minuteMS {
		t.Fatalf("oldest raw after retention = +%dm, want +90m", (oldest-base)/minuteMS)
	}
	// History over the deleted raw range still answers from rollups.
	again, _ := s.Bucketed(ctx, id, base, end, 0)
	if len(again) != 180 {
		t.Fatalf("1m after retention: %d points", len(again))
	}
}

func TestTopicLimit(t *testing.T) {
	s := openTest(t)
	w := NewWriter(s, time.Hour, 1_000_000, 2, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	for _, n := range []string{"a", "b", "c", "a"} {
		w.In() <- Reading{1, n, 1}
	}
	cancel()
	<-done
	var names []string
	for _, tp := range s.Topics() {
		names = append(names, tp.Name)
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("topics = %v", names)
	}
}

func TestPayloadTimestamp(t *testing.T) {
	recv := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).UnixMilli()
	want := time.Date(2026, 12, 8, 11, 30, 0, 0, time.UTC).UnixMilli()
	sec := want / 1000
	for _, c := range []struct {
		name, payload string
		wantTS        int64
		wantErr       bool
	}{
		{"seconds", fmt.Sprintf(`{"ts": %d, "v": 1}`, sec), want, false},
		{"fractional seconds", fmt.Sprintf(`{"ts": %d.25, "v": 1}`, sec), want + 250, false},
		{"milliseconds", fmt.Sprintf(`{"timestamp": %d, "v": 1}`, want), want, false},
		{"microseconds", fmt.Sprintf(`{"time": %d, "v": 1}`, want*1000), want, false},
		{"nanoseconds", fmt.Sprintf(`{"ts": %d, "v": 1}`, want*1_000_000), want, false},
		{"numeric string", fmt.Sprintf(`{"ts": "%d", "v": 1}`, sec), want, false},
		{"rfc3339", `{"ts": "2026-12-08T13:30:00+02:00", "v": 1}`, want, false},
		{"key priority", fmt.Sprintf(`{"time": 5, "ts": %d, "v": 1}`, sec), want, false},
		{"no timestamp", `{"v": 1}`, recv, false},
		{"bare number", `1`, recv, false},
		{"garbage", `{"ts": "yesterday", "v": 1}`, recv, true},
		{"unset clock, uptime seconds", `{"ts": 12, "v": 1}`, recv, true},
		{"unset clock, uptime ms", `{"ts": 4521000, "v": 1}`, recv, true},
		{"historical import, seconds", `{"ts": 788918400, "v": 1}`, 788918400000, false},
		{"historical import, ms", `{"ts": 788918400000, "v": 1}`, 788918400000, false},
		{"historical import, rfc3339", `{"ts": "1995-01-01T00:00:00Z", "v": 1}`, 788918400000, false},
		{"first moment of 1971", `{"ts": 31536000, "v": 1}`, 31536000000, false},
		{"far future", fmt.Sprintf(`{"ts": %d, "v": 1}`, (recv+48*hourMS)/1000), recv, true},
		{"bool", `{"ts": true, "v": 1}`, recv, true},
	} {
		rs, err := ParsePayload("d", []byte(c.payload), recv, DefaultTSKeys)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
		var vals []Reading
		for _, r := range rs {
			if r.Topic == "d/ts" || r.Topic == "d/timestamp" {
				t.Errorf("%s: timestamp stored as a reading: %+v", c.name, r)
			}
			if r.Topic == "d/v" || r.Topic == "d" {
				vals = append(vals, r)
			}
		}
		if len(vals) != 1 || vals[0].TS != c.wantTS {
			t.Errorf("%s: readings %+v, want one at %d", c.name, rs, c.wantTS)
		}
	}
}

// A late reading (device timestamp behind the rollup watermarks) must end up
// in the rollups exactly as if it had arrived on time.
func TestLateReadingPatchesRollups(t *testing.T) {
	late, onTime := openTest(t), openTest(t)
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	var rs []Reading
	for i := int64(0); i < 180; i++ {
		rs = append(rs, Reading{base + i*minuteMS, "a", float64(i)})
	}
	extra := []Reading{{base + 5*minuteMS + 30_000, "a", 1000}, {base + 70*minuteMS, "a", -5}}
	now := time.UnixMilli(base + 3*hourMS + 10_000)

	write(t, onTime, append(append([]Reading{}, rs...), extra...))
	if err := onTime.Rollup(now); err != nil {
		t.Fatal(err)
	}
	write(t, late, rs)
	if err := late.Rollup(now); err != nil {
		t.Fatal(err)
	}
	write(t, late, extra) // arrives after its minutes and hours were rolled up

	for _, tier := range []int64{minuteMS, hourMS} {
		q := `SELECT group_concat(ts||':'||n||':'||sum||':'||min||':'||max||':'||first_v||'@'||first_o||':'||last_v||'@'||last_o, ',')
			FROM (SELECT * FROM rollups WHERE tier=? ORDER BY ts)`
		var a, b string
		late.r.QueryRow(q, tier).Scan(&a)
		onTime.r.QueryRow(q, tier).Scan(&b)
		if a != b || a == "" {
			t.Fatalf("tier %s differs:\nlate:    %s\non time: %s", fmtWidth(tier), a, b)
		}
	}
}
