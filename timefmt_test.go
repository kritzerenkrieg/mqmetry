package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseAbsTime(t *testing.T) {
	want := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC).UnixMilli()
	for _, s := range []string{
		// epoch, every unit
		"1796724000", "1796724000.0", "1796724000000", "1796724000000000", "1796724000000000000",
		"1.796724e9",
		// ISO 8601 / RFC 3339 and relatives
		"2026-12-08T10:00:00Z", "2026-12-08T10:00:00.000Z", "2026-12-08T10:00:00,000Z",
		"2026-12-08T10:00Z", "2026-12-08 10:00:00", "2026-12-08 10:00", "2026-12-08T10:00:00",
		"2026-12-08T17:00:00+07:00", "2026-12-08T17:00:00+0700", "2026-12-08T17:00:00+07",
		"2026-12-08 17:00:00 +07:00", "2026-12-08T05:30:00-04:30",
		"2026-12-08 10:00:00 UTC", "2026-12-08 10:00:00 GMT", "2026-12-08t10:00:00z",
		"2026/12/08 10:00:00", "2026-12-8 10:00", " 2026-12-08T10:00:00Z ",
		"20261208T100000Z", "20261208T170000+0700", "20261208T100000",
		// HTTP / e-mail / C
		"Tue, 08 Dec 2026 10:00:00 GMT", "Tue, 08 Dec 2026 17:00:00 +0700", "Tue, 8 Dec 2026 10:00:00 GMT",
		"08 Dec 26 10:00 UTC", "Tuesday, 08-Dec-26 10:00:00 UTC",
		"Tue Dec  8 10:00:00 2026", "Tue Dec  8 10:00:00 UTC 2026",
		"2026-12-08 10:00:00 +0000 UTC",
	} {
		got, err := parseAbsTime(s)
		if err != nil || got != want {
			t.Errorf("parseAbsTime(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	if got, _ := parseAbsTime("2026-12-08"); got != time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).UnixMilli() {
		t.Errorf("date only = %d", got)
	}
	if got, _ := parseAbsTime("2026-12-08T10:00:00.123456789Z"); got != want+123 {
		t.Errorf("nanosecond fraction = %d", got)
	}
	for _, s := range []string{"", "yesterday", "2026-13-01", "2026-02-30", "2026-12-08T25:00", "10:00", "2026-12-08T10:00 Mars", "NaN", "Inf"} {
		if got, err := parseAbsTime(s); err == nil {
			t.Errorf("parseAbsTime(%q) = %d, want error", s, got)
		}
	}
}

func TestParseTimeParam(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	for s, want := range map[string]int64{
		"now": ms(0), "NOW": ms(0), "now-1h": ms(-time.Hour), "now - 15m": ms(-15 * time.Minute),
		"now+30s": ms(30 * time.Second), "-1h": ms(-time.Hour), "-7d": ms(-7 * 24 * time.Hour),
		"-1w": ms(-7 * 24 * time.Hour), "-1d12h": ms(-36 * time.Hour), "-1.5h": ms(-90 * time.Minute),
		"-500ms":               ms(-500 * time.Millisecond),
		"2026-12-08T09:00:00Z": ms(-time.Hour), "1796720400": ms(-time.Hour),
	} {
		got, err := parseTimeParam(s, now)
		if err != nil || got != want {
			t.Errorf("parseTimeParam(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"now-", "now-1x", "-h", "now1h", "-1h2"} {
		if got, err := parseTimeParam(s, now); err == nil {
			t.Errorf("parseTimeParam(%q) = %d, want error", s, got)
		}
	}
}

func TestPayloadTimeFormats(t *testing.T) {
	recv := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC).UnixMilli()
	want := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC).UnixMilli()
	for _, ts := range []string{`1796724000`, `1796724000000`, `"1796724000"`, `"2026-12-08 17:00:00+07:00"`,
		`"Tue, 08 Dec 2026 10:00:00 GMT"`, `"20261208T100000Z"`} {
		rs, err := ParsePayload("a", []byte(`{"ts":`+ts+`,"v":1}`), recv, DefaultTSKeys)
		if err != nil || len(rs) != 1 || rs[0].TS != want {
			t.Errorf("ts %s -> %+v %v", ts, rs, err)
		}
	}
}

func TestAPIRoutesAndErrors(t *testing.T) {
	s := openTest(t)
	base := time.Now().Add(-30 * time.Minute)
	write(t, s, []Reading{{base.UnixMilli(), "a", 1}})
	c := &client{t: t, h: NewAPI(s, NewHub(), false)}
	for _, q := range []string{
		"from=now-1h", "from=-1h&to=now", "from=" + base.Add(-time.Minute).UTC().Format(time.RFC3339),
		"from=" + itoa(base.Add(-time.Minute).Unix()), // seconds
	} {
		var out struct{ Series []series }
		json.Unmarshal(c.want("GET", "/api/history?topic=a&"+q, "", 200).Body.Bytes(), &out)
		if len(out.Series) != 1 || len(out.Series[0].V) != 1 {
			t.Errorf("history %s: %+v", q, out)
		}
	}
	check := func(method, path string, code int, allow string) {
		t.Helper()
		rec := c.want(method, path, "", code)
		var e struct{ Error string }
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error == "" {
			t.Errorf("%s %s: not a JSON error: %s %q", method, path, ct, rec.Body.String())
		}
		if allow != "" && !strings.Contains(rec.Header().Get("Allow"), allow) {
			t.Errorf("%s %s: Allow = %q", method, path, rec.Header().Get("Allow"))
		}
	}
	check("GET", "/api/history?topic=a&from=yesterday", 400, "")
	check("GET", "/api/history?topic=a&from=now&to=-1h", 400, "")
	check("GET", "/api/nope", 404, "")
	check("DELETE", "/api/topics", 405, "GET")
	// The old unprefixed paths are now the page's, not the API's.
	if rec := c.do("GET", "/topics", ""); strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Errorf("/topics still answers JSON")
	}
	c.want("GET", "/healthz", "", 200)
}

// TestLiveHandler: a real /api/live client receives a committed batch,
// filtered by its topic parameter.
func TestLiveHandler(t *testing.T) {
	s := openTest(t)
	hub := NewHub()
	srv := httptest.NewServer(NewAPI(s, hub, false))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/live?topic=a/%2B")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	rd := bufio.NewReader(resp.Body)
	// Wait for the handler to register, then broadcast until it arrives.
	done := make(chan string, 1)
	go func() {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				close(done)
				return
			}
			if strings.HasPrefix(line, "data: ") {
				done <- strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				return
			}
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		hub.Broadcast([]Reading{{1, "a/x", 1}, {2, "b/y", 2}, {3, "a/z", 3}})
		select {
		case got := <-done:
			if got != `[[1,"a/x",1],[3,"a/z",3]]` {
				t.Fatalf("event %s", got)
			}
			return
		case <-deadline:
			t.Fatal("no event")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
