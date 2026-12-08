package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Reading is one numeric sample. TS is unix milliseconds.
type Reading struct {
	TS    int64
	Topic string
	Value float64
}

const (
	maxJSONDepth  = 4
	maxJSONValues = 64
	// A payload timestamp further ahead than this, or inside 1970 (a device
	// clock that was never set, sending its uptime), is not trusted (B12,
	// B14). Anything from 1971 on is accepted, so historical data can be
	// imported.
	maxFutureSkew = 24 * time.Hour
	minValidTS    = int64(31_536_000_000) // 1971-01-01T00:00:00Z in unix ms
)

// DefaultTSKeys are the top-level JSON keys checked, in order, for a
// timestamp inside the payload (B12).
var DefaultTSKeys = []string{"ts", "timestamp", "time"}

// ParsePayload turns one MQTT message into zero or more readings.
//
//   - a bare number ("21.5") is one reading on the topic itself
//   - a JSON object/array is flattened: {"t":21.5} on a/b becomes a/b/t
//   - numeric strings ("4") count as numbers, booleans as 0/1
//   - anything else (ON, online, free text) is ignored
//
// Timestamps (B9, B12): in a JSON object, the first of tsKeys present at the
// top level is the reading time for every value in the message, and is not
// stored as a reading. recv (time of receipt, unix ms) is used when there is
// none. tsErr is set when a timestamp was present but could not be trusted.
func ParsePayload(topic string, payload []byte, recv int64, tsKeys []string) (out []Reading, tsErr error) {
	p := bytes.TrimSpace(payload)
	if len(p) == 0 {
		return nil, nil
	}
	if v, ok := parseNumber(string(p)); ok {
		return []Reading{{recv, topic, v}}, nil
	}
	if p[0] != '{' && p[0] != '[' {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(p))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, nil
	}
	ts := recv
	if obj, ok := doc.(map[string]any); ok {
		for _, k := range tsKeys {
			raw, present := obj[k]
			if !present {
				continue
			}
			delete(obj, k) // a timestamp is not a reading
			if t, err := parseTimestamp(raw, recv); err != nil {
				tsErr = fmt.Errorf("%s: field %q: %w; using receipt time", topic, k, err)
			} else {
				ts = t
			}
			break
		}
	}
	flatten(topic, doc, 0, ts, &out)
	return out, tsErr
}

// parseTimestamp reads a payload timestamp, as a JSON number or string, in
// any form parseAbsTime accepts (timefmt.go), and checks it is plausible.
func parseTimestamp(v any, recv int64) (int64, error) {
	var ms int64
	var err error
	switch x := v.(type) {
	case json.Number:
		ms, err = parseAbsTime(x.String())
	case string:
		ms, err = parseAbsTime(x)
	default:
		return 0, fmt.Errorf("unsupported type %T", v)
	}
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

func flatten(prefix string, v any, depth int, ts int64, out *[]Reading) {
	if len(*out) >= maxJSONValues {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		if depth >= maxJSONDepth {
			return
		}
		for k, child := range x {
			if k == "" || strings.ContainsAny(k, "/+#") {
				continue
			}
			flatten(prefix+"/"+k, child, depth+1, ts, out)
		}
	case []any:
		if depth >= maxJSONDepth {
			return
		}
		for i, child := range x {
			flatten(prefix+"/"+strconv.Itoa(i), child, depth+1, ts, out)
		}
	case json.Number:
		if f, ok := parseNumber(x.String()); ok {
			*out = append(*out, Reading{ts, prefix, f})
		}
	case string:
		if f, ok := parseNumber(strings.TrimSpace(x)); ok {
			*out = append(*out, Reading{ts, prefix, f})
		}
	case bool:
		f := 0.0
		if x {
			f = 1
		}
		*out = append(*out, Reading{ts, prefix, f})
	}
}

func parseNumber(s string) (float64, bool) {
	if s == "" || len(s) > 40 {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// topicMatches reports whether topic matches an MQTT filter (+ and #).
func topicMatches(filter, topic string) bool {
	f := strings.Split(filter, "/")
	t := strings.Split(topic, "/")
	for i, part := range f {
		if part == "#" {
			return true
		}
		if i >= len(t) {
			return false
		}
		if part != "+" && part != t[i] {
			return false
		}
	}
	return len(f) == len(t)
}

// limitedLog drops messages beyond one per interval, so a device with a broken
// clock cannot flood the journal.
type limitedLog struct {
	mu    sync.Mutex
	last  time.Time
	every time.Duration
	quiet int
}

func (l *limitedLog) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Since(l.last) < l.every {
		l.quiet++
		return
	}
	if l.quiet > 0 {
		format += fmt.Sprintf(" (%d similar messages suppressed)", l.quiet)
	}
	log.Printf(format, args...)
	l.last, l.quiet = time.Now(), 0
}

var tsLog = &limitedLog{every: time.Minute}

type Subscriber struct {
	client mqtt.Client
}

// StartSubscriber connects with a persistent session (CleanSession=false) and
// QoS 1 subscriptions, so QoS 1 messages published while mqmetry is down are
// queued by the broker and delivered on reconnect.
func StartSubscriber(cfg Config, s *Store, w *Writer) *Subscriber {
	out := w.In()
	handler := func(_ mqtt.Client, m mqtt.Message) {
		if m.Retained() && !cfg.StoreRetain {
			return // replayed last-known value, not a new reading
		}
		topic := m.Topic()
		for _, ex := range cfg.Exclude {
			if topicMatches(ex, topic) {
				return
			}
		}
		recv := time.Now().UnixMilli()
		s.RecordSample(topic, m.Payload(), recv)
		// A mapped topic becomes device records instead of flattened
		// readings (F1).
		if mp, _ := s.MappingForMessage(topic, m.Payload()); mp != nil {
			evs, tsErr := mp.Extract(topic, m.Payload(), recv)
			if tsErr != nil {
				tsLog.Printf("ingest: %v", tsErr)
			}
			for _, e := range evs {
				w.Events() <- e
			}
			return
		}
		readings, tsErr := ParsePayload(topic, m.Payload(), recv, cfg.TSKeys(topic))
		if tsErr != nil {
			tsLog.Printf("ingest: %v", tsErr)
		}
		// Blocking send: if the writer falls behind, back-pressure the
		// MQTT client instead of dropping data.
		for _, r := range readings {
			out <- r
		}
	}

	opts := mqtt.NewClientOptions().
		AddBroker(cfg.Broker).
		SetClientID(cfg.ClientID).
		SetUsername(cfg.Username).
		SetPassword(cfg.Password).
		SetCleanSession(false).
		SetAutoReconnect(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5 * time.Second).
		SetMaxReconnectInterval(30 * time.Second).
		SetKeepAlive(30 * time.Second).
		SetDefaultPublishHandler(handler)
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		filters := map[string]byte{}
		for _, f := range cfg.Subscribe {
			filters[f] = 1
		}
		if tok := c.SubscribeMultiple(filters, handler); tok.Wait() && tok.Error() != nil {
			log.Printf("mqtt: subscribe failed: %v", tok.Error())
			return
		}
		log.Printf("mqtt: connected, subscribed to %v", cfg.Subscribe)
	})
	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.Printf("mqtt: connection lost: %v (reconnecting)", err)
	})

	c := mqtt.NewClient(opts)
	// With ConnectRetry the token completes only once connected, so do not
	// wait on it: the HTTP side must come up even while the broker is down.
	// Retries run in the background until Stop.
	c.Connect()
	log.Printf("mqtt: connecting to %s", cfg.Broker)
	return &Subscriber{client: c}
}

func (s *Subscriber) Stop() {
	s.client.Disconnect(2000)
}
