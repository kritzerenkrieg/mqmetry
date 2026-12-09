package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/url"
	"sort"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS topics (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	last_ts    INTEGER,
	last_value REAL
);
CREATE TABLE IF NOT EXISTS readings (
	ts    INTEGER NOT NULL,  -- unix ms
	topic INTEGER NOT NULL,  -- topics.id
	value REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS readings_topic_ts ON readings(topic, ts);
CREATE INDEX IF NOT EXISTS readings_ts ON readings(ts);
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v INTEGER NOT NULL);
`

const (
	minuteMS = int64(60_000)
	hourMS   = int64(3_600_000)
)

type TopicInfo struct {
	ID        int64   `json:"-"`
	Name      string  `json:"topic"`
	LastTS    int64   `json:"last_ts"`
	LastValue float64 `json:"last_value"`
}

// Store wraps two pools on one file: a single-connection writer (SQLite
// allows one writer at a time) and a read pool that WAL lets run alongside it.
type Store struct {
	w, r *sql.DB

	mu               sync.RWMutex
	topics           map[string]*TopicInfo
	public           []string       // topics and filters on public dashboards (C12)
	publicDevices    map[int64]bool // devices with widgets on public dashboards
	publicDevFilters []DeviceFilter // filters of device-list widgets on public dashboards (G3)
	tiers            []Tier         // rollup tiers, finest first (ApplyTiers)

	mappings []*Mapping // device mappings by id (F1)
	samples  sampleBook // newest payload per topic (F3)
	devCache sync.Map   // "mapping\x00key" -> devices.id
}

func dsn(path string, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	}
	return "file:" + path + "?" + q.Encode()
}

func OpenStore(path string) (*Store, error) {
	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	if _, err := w.Exec(schema + tierSchema + authSchema + dashSchema + configSchema + deviceSchema); err != nil {
		w.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	s := &Store{w: w, r: r, topics: map[string]*TopicInfo{}, tiers: defaultTiers}
	if err := s.migrateOldRollups(); err != nil {
		s.Close()
		return nil, fmt.Errorf("migrate rollups: %w", err)
	}
	if err := s.seedConfig(); err != nil {
		s.Close()
		return nil, fmt.Errorf("config defaults: %w", err)
	}
	rows, err := w.Query(`SELECT id, name, COALESCE(last_ts,0), COALESCE(last_value,0) FROM topics`)
	if err != nil {
		s.Close()
		return nil, err
	}
	for rows.Next() {
		t := &TopicInfo{}
		if err := rows.Scan(&t.ID, &t.Name, &t.LastTS, &t.LastValue); err != nil {
			rows.Close()
			s.Close()
			return nil, err
		}
		s.topics[t.Name] = t
	}
	rows.Close() // the writer pool has one connection: free it before the next query
	if err := rows.Err(); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.adoptOrphans(); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.loadPublicFilters(); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.migrateDevices(); err != nil {
		s.Close()
		return nil, fmt.Errorf("devices: %w", err)
	}
	if err := s.loadMappings(); err != nil {
		s.Close()
		return nil, fmt.Errorf("mappings: %w", err)
	}
	if err := s.loadSamples(); err != nil {
		s.Close()
		return nil, fmt.Errorf("samples: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	s.r.Close()
	// Fold the WAL back into the main file so the .db is self-contained.
	_, _ = s.w.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return s.w.Close()
}

func (s *Store) Topics() []TopicInfo {
	s.mu.RLock()
	out := make([]TopicInfo, 0, len(s.topics))
	for _, t := range s.topics {
		out = append(out, *t)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Store) topicID(name string) (int64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.topics[name]
	if !ok {
		return 0, false
	}
	return t.ID, true
}

// ---------------------------------------------------------------- writer

type Writer struct {
	s         *Store
	in        chan Reading
	ev        chan Event
	every     time.Duration
	rows      int
	maxTopics int
	onFlush   func([]Reading)
	warned    bool
}

func NewWriter(s *Store, every time.Duration, rows, maxTopics int, onFlush func([]Reading)) *Writer {
	return &Writer{s: s, in: make(chan Reading, 50_000), ev: make(chan Event, 20_000), every: every, rows: rows, maxTopics: maxTopics, onFlush: onFlush}
}

func (w *Writer) In() chan<- Reading { return w.in }

// Events takes records of mapped payloads (F2).
func (w *Writer) Events() chan<- Event { return w.ev }

// Run batches readings and commits them in one transaction per flush. A failed
// commit keeps the batch and retries; nothing is dropped. On cancel it drains
// whatever is queued and flushes once more before returning.
func (w *Writer) Run(ctx context.Context) {
	tick := time.NewTicker(w.every)
	defer tick.Stop()
	var batch []Reading
	var evs []Event
	flush := func() {
		for len(batch) > 0 || len(evs) > 0 {
			err := w.flush(batch, evs)
			if err == nil {
				if w.onFlush != nil && len(batch) > 0 {
					w.onFlush(batch)
				}
				batch, evs = nil, nil
				return
			}
			log.Printf("db: flush of %d readings and %d records failed, retrying: %v", len(batch), len(evs), err)
			time.Sleep(time.Second)
		}
	}
	for {
		select {
		case r := <-w.in:
			batch = append(batch, r)
			if len(batch) >= w.rows {
				flush()
			}
		case e := <-w.ev:
			evs = append(evs, e)
			if len(evs) >= w.rows {
				flush()
			}
		case <-tick.C:
			flush()
		case <-ctx.Done():
			for {
				select {
				case r := <-w.in:
					batch = append(batch, r)
				case e := <-w.ev:
					evs = append(evs, e)
				default:
					flush()
					return
				}
			}
		}
	}
}

func (w *Writer) flush(batch []Reading, evs []Event) error {
	s := w.s
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	newTopics := map[string]*TopicInfo{}
	lookup := func(name string) (*TopicInfo, error) {
		s.mu.RLock()
		t, ok := s.topics[name]
		n := len(s.topics)
		s.mu.RUnlock()
		if ok {
			return t, nil
		}
		if t, ok := newTopics[name]; ok {
			return t, nil
		}
		if n+len(newTopics) >= w.maxTopics {
			if !w.warned {
				log.Printf("db: topic limit %d reached; ignoring new topics such as %q", w.maxTopics, name)
				w.warned = true
			}
			return nil, nil
		}
		var id int64
		if err := tx.QueryRow(`INSERT INTO topics(name) VALUES(?)
			ON CONFLICT(name) DO UPDATE SET name=excluded.name RETURNING id`, name).Scan(&id); err != nil {
			return nil, err
		}
		t = &TopicInfo{ID: id, Name: name}
		newTopics[name] = t
		return t, nil
	}

	ins, err := tx.Prepare(`INSERT INTO readings(ts, topic, value) VALUES(?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	type last struct {
		ts int64
		v  float64
	}
	// Readings stamped by the device can be late (B9): a reading older than a
	// tier's watermark lands in a bucket that was already rolled up, so that
	// bucket is updated here, in the same transaction (B14).
	tiers := s.Tiers()
	wms := make([]int64, len(tiers))
	for i, t := range tiers {
		if wms[i], _, err = getMetaTx(tx, wmKey(t.Width)); err != nil {
			return err
		}
	}
	lasts := map[*TopicInfo]last{}
	for _, r := range batch {
		t, err := lookup(r.Topic)
		if err != nil {
			return err
		}
		if t == nil {
			continue
		}
		if _, err := ins.Exec(r.TS, t.ID, r.Value); err != nil {
			return err
		}
		if err := patchLate(tx, tiers, wms, r, t.ID); err != nil {
			return err
		}
		if l, ok := lasts[t]; !ok || r.TS >= l.ts {
			lasts[t] = last{r.TS, r.Value}
		}
	}
	upd, err := tx.Prepare(`UPDATE topics SET last_ts=?1, last_value=?2 WHERE id=?3 AND (last_ts IS NULL OR last_ts<=?1)`)
	if err != nil {
		return err
	}
	defer upd.Close()
	for t, l := range lasts {
		if _, err := upd.Exec(l.ts, l.v, t.ID); err != nil {
			return err
		}
	}
	newDevices, err := s.writeEvents(tx, evs)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Only publish to the in-memory view after the commit succeeded.
	for k, id := range newDevices {
		s.devCache.Store(k, id)
	}
	s.mu.Lock()
	for name, t := range newTopics {
		s.topics[name] = t
	}
	for t, l := range lasts {
		if l.ts >= t.LastTS {
			t.LastTS, t.LastValue = l.ts, l.v
		}
	}
	s.mu.Unlock()
	return nil
}
