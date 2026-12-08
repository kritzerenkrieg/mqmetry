package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Settings live in the database (A10, A11). Only credentials, the auth
// switch and the database path come from the environment. Changes take
// effect at the next start.

const configSchema = `
CREATE TABLE IF NOT EXISTS config (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS subscriptions (filter TEXT PRIMARY KEY, position INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS exclusions (filter TEXT PRIMARY KEY, position INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS timestamp_fields (
	filter   TEXT NOT NULL,  -- MQTT topic filter
	field    TEXT NOT NULL,  -- top-level JSON key holding the reading time (B13)
	position INTEGER NOT NULL,
	PRIMARY KEY (filter, field)
);
CREATE TABLE IF NOT EXISTS tiers (
	width INTEGER PRIMARY KEY,  -- bucket width, ms
	keep  TEXT NOT NULL         -- retention, e.g. 90d; 0 = forever
);
`

// Config is everything mqmetry runs with.
type Config struct {
	// From the environment (A11a).
	DBPath   string
	Username string
	Password string
	AuthOn   bool

	// From the database.
	Broker       string
	ClientID     string
	Subscribe    []string
	Exclude      []string
	TSFields     []TSField
	StoreRetain  bool
	Listen       string
	MaxTopics    int
	RetainRaw    time.Duration
	RetainEvents time.Duration
	Tiers        []Tier
	FlushEvery   time.Duration
	FlushRows    int
}

// TSField names the payload key holding the time for topics matching Filter.
type TSField struct{ Filter, Field string }

// TSKeys returns the payload keys to try for a topic: the configured ones
// for matching filters first (B13), then the defaults (B12).
func (c *Config) TSKeys(topic string) []string {
	var out []string
	for _, f := range c.TSFields {
		if topicMatches(f.Filter, topic) {
			out = append(out, f.Field)
		}
	}
	if out == nil {
		return DefaultTSKeys
	}
	return append(out, DefaultTSKeys...)
}

type setting struct {
	key, def, help string
	check          func(string) error
}

// The topic cap (B10) defaults to 4096 and can be raised to at most this.
const maxTopicsLimit = 65536

func checkInt(lo, hi int) func(string) error {
	return func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			return fmt.Errorf("must be a whole number from %d to %d", lo, hi)
		}
		return nil
	}
}

func checkDur(allowZero bool) func(string) error {
	return func(v string) error {
		d, err := parseDuration(v)
		if err != nil || d < 0 || (d == 0 && !allowZero) {
			if allowZero {
				return errors.New("must be a duration such as 30s, 12h, 7d, or 0 for forever")
			}
			return errors.New("must be a positive duration such as 500ms or 1s")
		}
		return nil
	}
}

func checkBool(v string) error {
	if _, err := strconv.ParseBool(v); err != nil {
		return errors.New("must be true or false")
	}
	return nil
}

func checkBroker(v string) error {
	u, err := url.Parse(v)
	schemes := map[string]bool{"tcp": true, "ssl": true, "tls": true, "mqtt": true, "mqtts": true, "ws": true, "wss": true}
	if err != nil || u.Host == "" || !schemes[u.Scheme] {
		return errors.New("must be a URL such as tcp://host:1883 or ssl://host:8883")
	}
	if u.User != nil {
		return errors.New("put credentials in MQTT_USERNAME and MQTT_PASSWORD, not the URL")
	}
	return nil
}

func checkListen(v string) error {
	if _, _, err := net.SplitHostPort(v); err != nil {
		return errors.New("must be host:port, e.g. 127.0.0.1:8090 or :8090")
	}
	return nil
}

var settings = []setting{
	{"broker", "tcp://127.0.0.1:1883", "MQTT broker URL", checkBroker},
	{"client_id", "", "MQTT client id; empty means mqmetry-<hostname>. Keep it stable: the broker queues QoS 1 messages for it while mqmetry is down", nil},
	{"store_retained", "false", "also store retained messages replayed on connect", checkBool},
	{"listen", "127.0.0.1:8090", "HTTP listen address", checkListen},
	{"max_topics", "4096", "stop adding new topics beyond this many (1-65536)", checkInt(1, maxTopicsLimit)},
	{"retain_raw", "7d", "keep raw readings this long (0 = forever); never deleted before rolled up", checkDur(true)},
	{"retain_events", "90d", "keep device records this long (0 = forever); hourly aggregates are kept forever (F9)", checkDur(true)},
	{"flush_every", "1s", "commit buffered readings at least this often", checkDur(false)},
	{"flush_rows", "1000", "commit as soon as this many readings are buffered", checkInt(1, 100_000)},
}

func findSetting(key string) (setting, bool) {
	for _, s := range settings {
		if s.key == key {
			return s, true
		}
	}
	return setting{}, false
}

// seedConfig fills the list tables with their defaults once, when the
// database is new; after that they are whatever the user made them.
func (s *Store) seedConfig() error {
	var seeded int
	if err := s.w.QueryRow(`SELECT count(*) FROM meta WHERE k='config_seeded'`).Scan(&seeded); err != nil || seeded > 0 {
		return err
	}
	tx, err := s.w.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT OR IGNORE INTO subscriptions VALUES ('#', 1)`, nil},
		{`INSERT OR IGNORE INTO exclusions VALUES ('homeassistant/#', 1), ('$SYS/#', 2)`, nil},
		{`INSERT OR IGNORE INTO tiers VALUES (?, '0'), (?, '0')`, []any{minuteMS, hourMS}},
		{`INSERT INTO meta(k, v) VALUES ('config_seeded', 1)`, nil},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) configValue(key string) (string, bool, error) {
	var v string
	err := s.w.QueryRow(`SELECT value FROM config WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (s *Store) setting(key string) (string, error) {
	v, ok, err := s.configValue(key)
	if err != nil || ok {
		return v, err
	}
	st, _ := findSetting(key)
	return st.def, nil
}

func (s *Store) listColumn(table string) ([]string, error) {
	rows, err := s.w.Query(`SELECT filter FROM ` + table + ` ORDER BY position, filter`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) tsFields() ([]TSField, error) {
	rows, err := s.w.Query(`SELECT filter, field FROM timestamp_fields ORDER BY position, filter, field`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TSField
	for rows.Next() {
		var f TSField
		if err := rows.Scan(&f.Filter, &f.Field); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) storedTiers() ([]Tier, error) {
	rows, err := s.w.Query(`SELECT width, keep FROM tiers ORDER BY width`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tier
	for rows.Next() {
		var t Tier
		var keep string
		if err := rows.Scan(&t.Width, &keep); err != nil {
			return nil, err
		}
		if t.Keep, err = parseDuration(keep); err != nil {
			return nil, fmt.Errorf("tier %s: keep %q: %w", t.Name(), keep, err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// LoadSettings reads every database setting into c, checking each value.
func (s *Store) LoadSettings(c *Config) error {
	get := map[string]string{}
	for _, st := range settings {
		v, err := s.setting(st.key)
		if err != nil {
			return err
		}
		if st.check != nil {
			if err := st.check(v); err != nil {
				return fmt.Errorf("setting %s=%q: %v", st.key, v, err)
			}
		}
		get[st.key] = v
	}
	c.Broker = get["broker"]
	c.ClientID = get["client_id"]
	if c.ClientID == "" {
		host, _ := os.Hostname()
		c.ClientID = "mqmetry-" + host
	}
	c.StoreRetain, _ = strconv.ParseBool(get["store_retained"])
	c.Listen = get["listen"]
	c.MaxTopics, _ = strconv.Atoi(get["max_topics"])
	c.RetainRaw, _ = parseDuration(get["retain_raw"])
	c.RetainEvents, _ = parseDuration(get["retain_events"])
	c.FlushEvery, _ = parseDuration(get["flush_every"])
	c.FlushRows, _ = strconv.Atoi(get["flush_rows"])
	var err error
	if c.Subscribe, err = s.listColumn("subscriptions"); err != nil {
		return err
	}
	if c.Exclude, err = s.listColumn("exclusions"); err != nil {
		return err
	}
	if c.TSFields, err = s.tsFields(); err != nil {
		return err
	}
	if c.Tiers, err = s.storedTiers(); err != nil {
		return err
	}
	if _, err := checkTiers(c.Tiers); err != nil {
		return err
	}
	return nil
}

// parseDuration accepts Go durations plus d (day) and w (week) units;
// "0" means zero (forever, for retention).
func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "0" {
		return 0, nil
	}
	if d, ok := parseRelDur(s); ok {
		return d, nil
	}
	return 0, fmt.Errorf("bad duration %q", s)
}

// ---------------------------------------------------------------- CLI

const configUsage = `usage: mqmetry config [-db file] <command>

  list                                   every setting, list and tier (defaults marked)
  get <key>                              one setting
  set <key> <value>                      change a setting
  unset <key>                            back to the default
  add subscribe <filter>                 subscribe to an MQTT topic filter
  remove subscribe <filter>
  add exclude <filter>                   ignore topics matching a filter
  remove exclude <filter>
  add timestamp-field <filter> <field>   payload key holding the time for those topics
  remove timestamp-field <filter> <field>
  add tier <width> [keep]                rollup tier, e.g. "add tier 1d" or "add tier 1m 90d"
                                         (an existing width just gets the new keep)
  remove tier <width>                    drops the tier and its stored buckets at next start

Changes take effect at the next start of the service.
`

func runConfigCmd(dbPath string, args []string) error {
	if len(args) == 0 {
		return errors.New(configUsage)
	}
	s, err := OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer s.Close()
	argc := func(n int) error {
		if len(args) != n {
			return errors.New(configUsage)
		}
		return nil
	}
	switch args[0] {
	case "list":
		return s.printConfig()
	case "get":
		if err := argc(2); err != nil {
			return err
		}
		if _, ok := findSetting(args[1]); !ok {
			return fmt.Errorf("unknown setting %q (see: mqmetry config list)", args[1])
		}
		v, err := s.setting(args[1])
		if err == nil {
			fmt.Println(v)
		}
		return err
	case "set":
		if err := argc(3); err != nil {
			return err
		}
		st, ok := findSetting(args[1])
		if !ok {
			return fmt.Errorf("unknown setting %q (see: mqmetry config list)", args[1])
		}
		if st.check != nil {
			if err := st.check(args[2]); err != nil {
				return fmt.Errorf("%s: %v", st.key, err)
			}
		}
		_, err := s.w.Exec(`INSERT INTO config(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, st.key, args[2])
		return err
	case "unset":
		if err := argc(2); err != nil {
			return err
		}
		if _, ok := findSetting(args[1]); !ok {
			return fmt.Errorf("unknown setting %q", args[1])
		}
		_, err := s.w.Exec(`DELETE FROM config WHERE key=?`, args[1])
		return err
	case "add", "remove":
		if len(args) < 3 {
			return errors.New(configUsage)
		}
		return s.editList(args[0] == "add", args[1], args[2:])
	}
	return errors.New(configUsage)
}

func (s *Store) editList(add bool, list string, vals []string) error {
	nextPos := func(table string) (int, error) {
		var n int
		err := s.w.QueryRow(`SELECT COALESCE(max(position), 0) + 1 FROM ` + table).Scan(&n)
		return n, err
	}
	removed := func(res sql.Result, err error) error {
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errors.New("not in the list")
		}
		return nil
	}
	switch list {
	case "subscribe", "exclude":
		table := map[string]string{"subscribe": "subscriptions", "exclude": "exclusions"}[list]
		if len(vals) != 1 {
			return errors.New(configUsage)
		}
		if !validFilter(vals[0]) {
			return fmt.Errorf("bad MQTT topic filter %q", vals[0])
		}
		if !add {
			return removed(s.w.Exec(`DELETE FROM `+table+` WHERE filter=?`, vals[0]))
		}
		pos, err := nextPos(table)
		if err != nil {
			return err
		}
		_, err = s.w.Exec(`INSERT OR IGNORE INTO `+table+`(filter, position) VALUES (?, ?)`, vals[0], pos)
		return err
	case "timestamp-field":
		if len(vals) != 2 {
			return errors.New(configUsage)
		}
		if !validFilter(vals[0]) || vals[1] == "" {
			return errors.New("give an MQTT topic filter and a payload key")
		}
		if !add {
			return removed(s.w.Exec(`DELETE FROM timestamp_fields WHERE filter=? AND field=?`, vals[0], vals[1]))
		}
		pos, err := nextPos("timestamp_fields")
		if err != nil {
			return err
		}
		_, err = s.w.Exec(`INSERT OR IGNORE INTO timestamp_fields(filter, field, position) VALUES (?, ?, ?)`, vals[0], vals[1], pos)
		return err
	case "tier":
		if len(vals) < 1 || len(vals) > 2 || (!add && len(vals) != 1) {
			return errors.New(configUsage)
		}
		w, err := parseWidth(vals[0])
		if err != nil {
			return err
		}
		cur, err := s.storedTiers()
		if err != nil {
			return err
		}
		next := []Tier{}
		for _, t := range cur {
			if t.Width != w {
				next = append(next, t)
			}
		}
		if !add {
			if len(next) == len(cur) {
				return errors.New("no such tier")
			}
		}
		keep := "0"
		if add {
			if len(vals) == 2 {
				keep = vals[1]
			}
			if err := checkDur(true)(keep); err != nil {
				return fmt.Errorf("keep: %v", err)
			}
			d, _ := parseDuration(keep)
			next = append(next, Tier{w, d})
		}
		if _, err := checkTiers(next); err != nil {
			return err
		}
		if !add {
			_, err = s.w.Exec(`DELETE FROM tiers WHERE width=?`, w)
			return err
		}
		_, err = s.w.Exec(`INSERT INTO tiers(width, keep) VALUES (?, ?) ON CONFLICT(width) DO UPDATE SET keep=excluded.keep`, w, keep)
		return err
	}
	return fmt.Errorf("unknown list %q (subscribe, exclude, timestamp-field, tier)", list)
}

func fmtKeep(d time.Duration) string {
	if d == 0 {
		return "forever"
	}
	if d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return d.String()
}

func (s *Store) printConfig() error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SETTING\tVALUE\t\tDESCRIPTION")
	for _, st := range settings {
		v, ok, err := s.configValue(st.key)
		if err != nil {
			return err
		}
		mark := ""
		if !ok {
			v, mark = st.def, "(default)"
		}
		if v == "" {
			v = `""`
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", st.key, v, mark, st.help)
	}
	tw.Flush()
	sub, err := s.listColumn("subscriptions")
	if err != nil {
		return err
	}
	exc, err := s.listColumn("exclusions")
	if err != nil {
		return err
	}
	fmt.Printf("\nsubscribe:        %s\n", strings.Join(sub, "  "))
	fmt.Printf("exclude:          %s\n", strings.Join(exc, "  "))
	tsf, err := s.tsFields()
	if err != nil {
		return err
	}
	fmt.Print("timestamp fields: ")
	if len(tsf) == 0 {
		fmt.Print("(none)")
	}
	for _, f := range tsf {
		fmt.Printf("%s -> %s  ", f.Filter, f.Field)
	}
	fmt.Printf("; then %s\n", strings.Join(DefaultTSKeys, ", "))
	ts, err := s.storedTiers()
	if err != nil {
		return err
	}
	fmt.Print("tiers:            ")
	if len(ts) == 0 {
		fmt.Print("(none)")
	}
	for _, t := range ts {
		fmt.Printf("%s kept %s  ", t.Name(), fmtKeep(t.Keep))
	}
	fmt.Println()
	return nil
}

// ---------------------------------------------------------------- maintenance

// RunMaintenance rolls data up through the tiers every 30 s and applies
// retention every 10 min. Watermarks make it resumable after downtime.
func RunMaintenance(ctx context.Context, s *Store, cfg Config) {
	rollTick := time.NewTicker(30 * time.Second)
	defer rollTick.Stop()
	retTick := time.NewTicker(10 * time.Minute)
	defer retTick.Stop()
	roll := func() {
		if err := s.Rollup(time.Now()); err != nil {
			log.Printf("rollup: %v", err)
		}
		if err := s.AggregateEvents(time.Now()); err != nil {
			log.Printf("event aggregates: %v", err)
		}
		if err := s.FlushSamples(); err != nil {
			log.Printf("samples: %v", err)
		}
	}
	retain := func() {
		if err := s.Retention(time.Now(), cfg.RetainRaw); err != nil {
			log.Printf("retention: %v", err)
		}
		if err := s.RetainEvents(time.Now(), cfg.RetainEvents); err != nil {
			log.Printf("event retention: %v", err)
		}
		if err := s.CleanSessions(time.Now()); err != nil {
			log.Printf("sessions: %v", err)
		}
	}
	roll()
	retain()
	for {
		select {
		case <-ctx.Done():
			return
		case <-rollTick.C:
			roll()
		case <-retTick.C:
			retain()
		}
	}
}
