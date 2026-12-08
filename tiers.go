package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Rollup tiers (C3, C6, C7, C9, C11): one generic table, any number of
// tiers, each width a whole multiple of the previous. Buckets keep n, sum,
// min, max and the first and last value with their time, so range statistics
// (C8) can be answered exactly from whole buckets.

const tierSchema = `
CREATE TABLE IF NOT EXISTS rollups (
	tier    INTEGER NOT NULL,  -- bucket width in ms
	topic   INTEGER NOT NULL,  -- topics.id
	ts      INTEGER NOT NULL,  -- bucket start, unix ms
	n       INTEGER NOT NULL,
	sum     REAL NOT NULL,
	min     REAL NOT NULL,
	max     REAL NOT NULL,
	first_v REAL NOT NULL,     -- earliest value in the bucket
	first_o INTEGER NOT NULL,  -- its time, ms after ts
	last_v  REAL NOT NULL,     -- latest value
	last_o  INTEGER NOT NULL,
	PRIMARY KEY (tier, topic, ts)
) WITHOUT ROWID;
`

// Tier is one stored rollup resolution.
type Tier struct {
	Width int64         // bucket width, ms
	Keep  time.Duration // retention, 0 = forever
}

func (t Tier) Name() string { return fmtWidth(t.Width) }

var defaultTiers = []Tier{{minuteMS, 0}, {hourMS, 0}}

// fmtWidth writes a width in the largest unit that divides it: 1m, 1h, 1d, 90s.
func fmtWidth(ms int64) string {
	for _, u := range []struct {
		n int64
		s string
	}{{24 * hourMS, "d"}, {hourMS, "h"}, {minuteMS, "m"}, {1000, "s"}} {
		if ms%u.n == 0 {
			return strconv.FormatInt(ms/u.n, 10) + u.s
		}
	}
	return strconv.FormatInt(ms, 10) + "ms"
}

// parseWidth reads "1m", "1h", "1d", "30s", "1h30m".
func parseWidth(s string) (int64, error) {
	d, ok := parseRelDur(strings.TrimSpace(s))
	if !ok || d%time.Second != 0 || d <= 0 {
		return 0, fmt.Errorf("bad tier width %q (use whole seconds, e.g. 1m, 1h, 1d)", s)
	}
	return d.Milliseconds(), nil
}

// checkTiers sorts tiers and checks the multiple rule (C9).
func checkTiers(ts []Tier) ([]Tier, error) {
	ts = append([]Tier(nil), ts...)
	sort.Slice(ts, func(i, j int) bool { return ts[i].Width < ts[j].Width })
	for i, t := range ts {
		if t.Width < 1000 || t.Width > 366*24*hourMS {
			return nil, fmt.Errorf("tier %s: width must be between 1s and 366d", t.Name())
		}
		if i > 0 && t.Width%ts[i-1].Width != 0 {
			return nil, fmt.Errorf("tier %s is not a whole multiple of %s", t.Name(), ts[i-1].Name())
		}
		if i > 0 && t.Width == ts[i-1].Width {
			return nil, fmt.Errorf("tier %s twice", t.Name())
		}
	}
	return ts, nil
}

func wmKey(w int64) string { return "wm:" + strconv.FormatInt(w, 10) }

// ApplyTiers makes ts the stored tiers. Tiers no longer configured are
// deleted with their data; new ones start without a watermark and are
// rebuilt by Rollup from the finest data kept (C9).
func (s *Store) ApplyTiers(ts []Tier) error {
	ts, err := checkTiers(ts)
	if err != nil {
		return err
	}
	want := map[int64]bool{}
	for _, t := range ts {
		want[t.Width] = true
	}
	rows, err := s.w.Query(`SELECT k FROM meta WHERE k LIKE 'wm:%'`)
	if err != nil {
		return err
	}
	var gone []int64
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		w, err := strconv.ParseInt(strings.TrimPrefix(k, "wm:"), 10, 64)
		if err != nil {
			continue // not a tier watermark
		}
		if !want[w] {
			gone = append(gone, w)
		}
	}
	rows.Close()
	for _, w := range gone {
		log.Printf("tiers: removing tier %s and its data", fmtWidth(w))
		if _, err := s.w.Exec(`DELETE FROM rollups WHERE tier=?`, w); err != nil {
			return err
		}
		if _, err := s.w.Exec(`DELETE FROM meta WHERE k=?`, wmKey(w)); err != nil {
			return err
		}
	}
	// Rows of tiers without a watermark (a removal interrupted midway).
	if _, err := s.w.Exec(`DELETE FROM rollups WHERE tier NOT IN (SELECT CAST(substr(k, 4) AS INTEGER) FROM meta WHERE k LIKE 'wm:%')
		AND tier NOT IN (`+placeholders(len(ts))+`)`, widths(ts)...); err != nil {
		return err
	}
	s.mu.Lock()
	s.tiers = ts
	s.mu.Unlock()
	return nil
}

func placeholders(n int) string {
	if n == 0 {
		return "NULL"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func widths(ts []Tier) []any {
	out := make([]any, len(ts))
	for i, t := range ts {
		out[i] = t.Width
	}
	return out
}

func (s *Store) Tiers() []Tier {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tiers
}

// TierByName finds a configured tier by its name ("1m").
func (s *Store) TierByName(name string) (int, bool) {
	for i, t := range s.Tiers() {
		if t.Name() == name {
			return i, true
		}
	}
	return 0, false
}

func (s *Store) meta(k string) (int64, bool) {
	var v int64
	err := s.r.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	return v, err == nil
}

func getMetaTx(tx *sql.Tx, k string) (int64, bool, error) {
	var v int64
	err := tx.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return v, err == nil, err
}

func setMeta(tx *sql.Tx, k string, v int64) error {
	_, err := tx.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// wms returns each tier's watermark: everything before it is rolled up.
// A tier not started yet has watermark 0 (nothing rolled up).
func (s *Store) wms(ts []Tier) []int64 {
	out := make([]int64, len(ts))
	for i, t := range ts {
		out[i], _ = s.meta(wmKey(t.Width))
	}
	return out
}

// ---------------------------------------------------------------- rollup

const rollupGrace = 5 * time.Second // let the last flush of a bucket land first

// Rollup advances every tier as far as its source allows: the finest tier
// up to the last closed bucket of raw data, each coarser tier up to the
// watermark of the one below. A step covers at most a day (or one bucket),
// so a long catch-up does not hold the write lock for long.
func (s *Store) Rollup(now time.Time) error {
	ts := s.Tiers()
	if len(ts) == 0 {
		return nil
	}
	end := now.Add(-rollupGrace).UnixMilli()
	for {
		done, err := s.rollupStep(ts, end)
		if err != nil || done {
			return err
		}
	}
}

func (s *Store) rollupStep(ts []Tier, end int64) (bool, error) {
	tx, err := s.w.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	done := true
	srcEnd := end
	for i, t := range ts {
		W := t.Width
		target := srcEnd / W * W
		wm, ok, err := getMetaTx(tx, wmKey(W))
		if err != nil {
			return false, err
		}
		if !ok {
			// New tier: start at the oldest data of its source.
			var first sql.NullInt64
			q := `SELECT min(ts) FROM readings`
			args := []any{}
			if i > 0 {
				q, args = `SELECT min(ts) FROM rollups WHERE tier=?`, []any{ts[i-1].Width}
			}
			if err := tx.QueryRow(q, args...).Scan(&first); err != nil {
				return false, err
			}
			wm = target
			if first.Valid && first.Int64/W*W < target {
				wm = first.Int64 / W * W
			}
		}
		hi := min(target, (wm+max(24*hourMS, W))/W*W)
		if wm < hi {
			if err := rollInto(tx, ts, i, wm, hi); err != nil {
				return false, err
			}
			wm = hi
		}
		if err := setMeta(tx, wmKey(W), wm); err != nil {
			return false, err
		}
		if wm < target {
			done = false
		}
		srcEnd = wm
	}
	return done, tx.Commit()
}

// rollInto fills tier i for [lo, hi) from its source: raw readings for the
// finest tier, the tier below otherwise.
func rollInto(tx *sql.Tx, ts []Tier, i int, lo, hi int64) error {
	W := ts[i].Width
	if i == 0 {
		_, err := tx.Exec(`INSERT OR REPLACE INTO rollups(tier, topic, ts, n, sum, min, max, first_v, first_o, last_v, last_o)
			SELECT ?1, g.topic, g.b, g.n, g.s, g.mn, g.mx,
				(SELECT value FROM readings r WHERE r.topic=g.topic AND r.ts=g.f ORDER BY rowid LIMIT 1), g.f-g.b,
				(SELECT value FROM readings r WHERE r.topic=g.topic AND r.ts=g.l ORDER BY rowid DESC LIMIT 1), g.l-g.b
			FROM (SELECT topic, ts/?1*?1 AS b, count(*) AS n, sum(value) AS s, min(value) AS mn, max(value) AS mx,
				min(ts) AS f, max(ts) AS l
				FROM readings WHERE ts>=?2 AND ts<?3 GROUP BY 1, 2) g`, W, lo, hi)
		return err
	}
	S := ts[i-1].Width
	_, err := tx.Exec(`INSERT OR REPLACE INTO rollups(tier, topic, ts, n, sum, min, max, first_v, first_o, last_v, last_o)
		SELECT ?1, g.topic, g.b, g.n, g.s, g.mn, g.mx,
			(SELECT first_v FROM rollups r WHERE r.tier=?4 AND r.topic=g.topic AND r.ts>=g.b AND r.ts<g.b+?1 ORDER BY r.ts LIMIT 1), g.f-g.b,
			(SELECT last_v FROM rollups r WHERE r.tier=?4 AND r.topic=g.topic AND r.ts>=g.b AND r.ts<g.b+?1 ORDER BY r.ts DESC LIMIT 1), g.l-g.b
		FROM (SELECT topic, ts/?1*?1 AS b, sum(n) AS n, sum(sum) AS s, min(min) AS mn, max(max) AS mx,
			min(ts+first_o) AS f, max(ts+last_o) AS l
			FROM rollups WHERE tier=?4 AND ts>=?2 AND ts<?3 GROUP BY 1, 2) g`, W, lo, hi, S)
	return err
}

// patchLate adds a reading to every tier that has already rolled up its
// bucket, inside the writer's transaction (B14). The result equals what
// Rollup would have produced had the reading been on time.
func patchLate(tx *sql.Tx, ts []Tier, wms []int64, r Reading, topic int64) error {
	for i, t := range ts {
		if r.TS >= wms[i] {
			return nil // coarser tiers have even older watermarks
		}
		b := r.TS / t.Width * t.Width
		off := r.TS - b
		if _, err := tx.Exec(`INSERT INTO rollups(tier, topic, ts, n, sum, min, max, first_v, first_o, last_v, last_o)
			VALUES (?,?,?,1,?,?,?,?,?,?,?)
			ON CONFLICT(tier, topic, ts) DO UPDATE SET n=n+1, sum=sum+excluded.sum,
				min=min(min, excluded.min), max=max(max, excluded.max),
				first_v=CASE WHEN excluded.first_o < first_o THEN excluded.first_v ELSE first_v END,
				first_o=min(first_o, excluded.first_o),
				last_v=CASE WHEN excluded.last_o >= last_o THEN excluded.last_v ELSE last_v END,
				last_o=max(last_o, excluded.last_o)`,
			t.Width, topic, b, r.Value, r.Value, r.Value, r.Value, off, r.Value, off); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- retention

// Retention deletes data older than each level's limit, in small chunks.
// Nothing is deleted before the next coarser tier has rolled it up (D2), so
// raw data is kept until the finest tier has it, and so on.
func (s *Store) Retention(now time.Time, keepRaw time.Duration) error {
	nowMS := now.UnixMilli()
	ts := s.Tiers()
	wms := s.wms(ts)
	if keepRaw > 0 {
		cut := nowMS - keepRaw.Milliseconds()
		if len(ts) > 0 {
			cut = min(cut, wms[0])
		}
		for {
			res, err := s.w.Exec(`DELETE FROM readings WHERE rowid IN
				(SELECT rowid FROM readings WHERE ts<? LIMIT 5000)`, cut)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n < 5000 {
				break
			}
		}
		if _, err := s.w.Exec(`INSERT INTO meta(k,v) VALUES('cut:raw',?) ON CONFLICT(k) DO UPDATE SET v=max(v, excluded.v)`, cut); err != nil {
			return err
		}
	}
	topics := s.Topics()
	for i, t := range ts {
		if t.Keep <= 0 {
			continue
		}
		cut := nowMS - t.Keep.Milliseconds()
		if i+1 < len(ts) {
			cut = min(cut, wms[i+1])
		}
		for _, tp := range topics {
			if _, err := s.w.Exec(`DELETE FROM rollups WHERE tier=? AND topic=? AND ts<?`, t.Width, tp.ID, cut); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- queries

// Point is one value of a series: a raw reading or a bucket.
type Point struct {
	TS            int64
	Avg, Min, Max float64
	N             int64
}

// agg accumulates readings or buckets.
type agg struct {
	n             int64
	sum, min, max float64
	fts, lts      int64 // time of the first and last value
	fv, lv        float64
}

func (a *agg) merge(b agg) {
	if b.n == 0 {
		return
	}
	if a.n == 0 {
		*a = b
		return
	}
	a.n += b.n
	a.sum += b.sum
	a.min = min(a.min, b.min)
	a.max = max(a.max, b.max)
	if b.fts < a.fts {
		a.fts, a.fv = b.fts, b.fv
	}
	if b.lts >= a.lts {
		a.lts, a.lv = b.lts, b.lv
	}
}

// Raw returns raw readings for one topic in [from, to).
func (s *Store) Raw(ctx context.Context, topic int64, from, to int64, limit int) ([]Point, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT ts, value FROM readings
		WHERE topic=? AND ts>=? AND ts<? ORDER BY ts LIMIT ?`, topic, from, to, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Point
	for rows.Next() {
		var p Point
		if err := rows.Scan(&p.TS, &p.Avg); err != nil {
			return nil, err
		}
		p.Min, p.Max, p.N = p.Avg, p.Avg, 1
		out = append(out, p)
	}
	return out, rows.Err()
}

// Bucketed returns min/avg/max per bucket of tier ti in [from, to). Stored
// buckets are used up to the tier's watermark; the part after it is
// aggregated on the fly from finer data, so the newest bucket is never
// missing (C3).
func (s *Store) Bucketed(ctx context.Context, topic int64, from, to int64, ti int) ([]Point, error) {
	ts := s.Tiers()
	W := ts[ti].Width
	buckets := map[int64]*agg{}
	if err := s.collect(ctx, ts, s.wms(ts), topic, from/W*W, to, ti, W, buckets); err != nil {
		return nil, err
	}
	out := make([]Point, 0, len(buckets))
	for b, a := range buckets {
		out = append(out, Point{TS: b, Avg: a.sum / float64(a.n), Min: a.min, Max: a.max, N: a.n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out, nil
}

// collect adds the data of level (tier index, or -1 for raw) in [lo, hi)
// to buckets of width W.
func (s *Store) collect(ctx context.Context, ts []Tier, wms []int64, topic, lo, hi int64, level int, W int64, into map[int64]*agg) error {
	if lo >= hi {
		return nil
	}
	add := func(b int64, a agg) {
		if x := into[b]; x != nil {
			x.merge(a)
		} else {
			into[b] = &a
		}
	}
	if level < 0 {
		rows, err := s.r.QueryContext(ctx, `SELECT ts/?1*?1, count(*), sum(value), min(value), max(value) FROM readings
			WHERE topic=?2 AND ts>=?3 AND ts<?4 GROUP BY 1`, W, topic, lo, hi)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b int64
			var a agg
			if err := rows.Scan(&b, &a.n, &a.sum, &a.min, &a.max); err != nil {
				return err
			}
			add(b, a)
		}
		return rows.Err()
	}
	if top := min(hi, wms[level]); lo < top {
		rows, err := s.r.QueryContext(ctx, `SELECT ts, n, sum, min, max FROM rollups
			WHERE tier=? AND topic=? AND ts>=? AND ts<?`, ts[level].Width, topic, lo, top)
		if err != nil {
			return err
		}
		for rows.Next() {
			var b int64
			var a agg
			if err := rows.Scan(&b, &a.n, &a.sum, &a.min, &a.max); err != nil {
				rows.Close()
				return err
			}
			add(b/W*W, a)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return s.collect(ctx, ts, wms, topic, max(lo, wms[level]), hi, level-1, W, into)
}

// Stats is the result of a range statistics query (C8).
type Stats struct {
	Count       int64    `json:"count"`
	Min         *float64 `json:"min"`
	Max         *float64 `json:"max"`
	Avg         *float64 `json:"avg"`
	Sum         float64  `json:"sum"`
	First       *float64 `json:"first"`
	FirstTS     *int64   `json:"first_ts"`
	Last        *float64 `json:"last"`
	LastTS      *int64   `json:"last_ts"`
	Approximate bool     `json:"approximate"`
}

// RangeStats answers count/min/max/avg/sum/first/last for exactly
// [from, to): whole buckets of the coarsest tier that fits, finer tiers for
// the partial edges, raw data for the finest edges. Where those raw edges
// are past retention, the finest tier's buckets are used whole and the
// result is marked approximate.
func (s *Store) RangeStats(ctx context.Context, topic, from, to int64) (Stats, error) {
	ts := s.Tiers()
	wms := s.wms(ts)
	cut, _ := s.meta("cut:raw")
	var st statsCtx
	st.s, st.ctx, st.ts, st.wms, st.cut, st.topic = s, ctx, ts, wms, cut, topic
	a, err := st.rangeAgg(from, to, len(ts)-1)
	if err != nil {
		return Stats{}, err
	}
	out := Stats{Count: a.n, Sum: a.sum, Approximate: st.approx}
	if a.n > 0 {
		avg := a.sum / float64(a.n)
		out.Min, out.Max, out.Avg = &a.min, &a.max, &avg
		out.First, out.FirstTS, out.Last, out.LastTS = &a.fv, &a.fts, &a.lv, &a.lts
	}
	return out, nil
}

type statsCtx struct {
	s      *Store
	ctx    context.Context
	ts     []Tier
	wms    []int64
	cut    int64
	topic  int64
	approx bool
}

func (c *statsCtx) rangeAgg(lo, hi int64, level int) (agg, error) {
	var out agg
	if lo >= hi {
		return out, nil
	}
	if level < 0 {
		return c.rawAgg(lo, hi)
	}
	W := c.ts[level].Width
	a, b := (lo+W-1)/W*W, hi/W*W
	if lo < 0 {
		a = lo / W * W // integer division rounds toward zero
	}
	if a >= b {
		return c.rangeAgg(lo, hi, level-1)
	}
	left, err := c.rangeAgg(lo, a, level-1)
	if err != nil {
		return out, err
	}
	mid, err := c.tierAgg(a, b, level)
	if err != nil {
		return out, err
	}
	right, err := c.rangeAgg(b, hi, level-1)
	if err != nil {
		return out, err
	}
	out.merge(left)
	out.merge(mid)
	out.merge(right)
	return out, nil
}

// tierAgg sums whole buckets of level in [a, b), both bucket-aligned; the
// part past the tier's watermark comes from finer data.
func (c *statsCtx) tierAgg(a, b int64, level int) (agg, error) {
	var out agg
	W := c.ts[level].Width
	if top := min(b, c.wms[level]); a < top {
		var n sql.NullInt64
		var sum, mn, mx sql.NullFloat64
		if err := c.s.r.QueryRowContext(c.ctx, `SELECT sum(n), sum(sum), min(min), max(max) FROM rollups
			WHERE tier=? AND topic=? AND ts>=? AND ts<?`, W, c.topic, a, top).Scan(&n, &sum, &mn, &mx); err != nil {
			return out, err
		}
		if n.Valid && n.Int64 > 0 {
			out = agg{n: n.Int64, sum: sum.Float64, min: mn.Float64, max: mx.Float64}
			if err := c.s.r.QueryRowContext(c.ctx, `SELECT ts+first_o, first_v FROM rollups
				WHERE tier=? AND topic=? AND ts>=? AND ts<? ORDER BY ts LIMIT 1`, W, c.topic, a, top).Scan(&out.fts, &out.fv); err != nil {
				return out, err
			}
			if err := c.s.r.QueryRowContext(c.ctx, `SELECT ts+last_o, last_v FROM rollups
				WHERE tier=? AND topic=? AND ts>=? AND ts<? ORDER BY ts DESC LIMIT 1`, W, c.topic, a, top).Scan(&out.lts, &out.lv); err != nil {
				return out, err
			}
		}
	}
	if from := max(a, c.wms[level]); from < b {
		tail, err := c.rangeAgg(from, b, level-1)
		if err != nil {
			return out, err
		}
		out.merge(tail)
	}
	return out, nil
}

// rawAgg aggregates raw readings in [lo, hi). Before the raw retention cut
// the readings are gone: the finest tier's buckets covering that part are
// used whole instead, and the result is approximate.
func (c *statsCtx) rawAgg(lo, hi int64) (agg, error) {
	var out agg
	if lo < c.cut && len(c.ts) > 0 {
		W := c.ts[0].Width
		e := (min(hi, c.cut) + W - 1) / W * W // whole finest buckets up to past the cut
		part, err := c.tierAgg(lo/W*W, e, 0)
		if err != nil {
			return out, err
		}
		if part.n > 0 {
			c.approx = true
		}
		out.merge(part)
		lo = max(lo, e)
		if lo >= hi {
			return out, nil
		}
	}
	var n int64
	var sum, mn, mx sql.NullFloat64
	if err := c.s.r.QueryRowContext(c.ctx, `SELECT count(*), sum(value), min(value), max(value) FROM readings
		WHERE topic=? AND ts>=? AND ts<?`, c.topic, lo, hi).Scan(&n, &sum, &mn, &mx); err != nil {
		return out, err
	}
	if n == 0 {
		return out, nil
	}
	r := agg{n: n, sum: sum.Float64, min: mn.Float64, max: mx.Float64}
	if err := c.s.r.QueryRowContext(c.ctx, `SELECT ts, value FROM readings WHERE topic=? AND ts>=? AND ts<?
		ORDER BY ts, rowid LIMIT 1`, c.topic, lo, hi).Scan(&r.fts, &r.fv); err != nil {
		return out, err
	}
	if err := c.s.r.QueryRowContext(c.ctx, `SELECT ts, value FROM readings WHERE topic=? AND ts>=? AND ts<?
		ORDER BY ts DESC, rowid DESC LIMIT 1`, c.topic, lo, hi).Scan(&r.lts, &r.lv); err != nil {
		return out, err
	}
	out.merge(r)
	return out, nil
}

// migrateOldRollups moves data from the earlier fixed rollup_1m/rollup_1h
// tables, if a database still has them, into the generic table.
func (s *Store) migrateOldRollups() error {
	for _, old := range []struct {
		table string
		w     int64
		wm    string
	}{{"rollup_1m", minuteMS, "wm_1m"}, {"rollup_1h", hourMS, "wm_1h"}} {
		var n int
		if err := s.w.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, old.table).Scan(&n); err != nil || n == 0 {
			continue
		}
		log.Printf("tiers: migrating %s", old.table)
		tx, err := s.w.Begin()
		if err != nil {
			return err
		}
		// First and last are not known for old buckets: use the average at
		// the bucket's middle.
		stmts := []string{
			fmt.Sprintf(`INSERT OR IGNORE INTO rollups(tier, topic, ts, n, sum, min, max, first_v, first_o, last_v, last_o)
				SELECT %d, topic, ts, n, sum, min, max, sum/n, %d, sum/n, %d FROM %s`, old.w, old.w/2, old.w/2, old.table),
			fmt.Sprintf(`INSERT OR IGNORE INTO meta(k, v) SELECT '%s', v FROM meta WHERE k='%s'`, wmKey(old.w), old.wm),
			fmt.Sprintf(`DELETE FROM meta WHERE k='%s'`, old.wm),
			`DROP TABLE ` + old.table,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
