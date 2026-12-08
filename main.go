// mqmetry: subscribe to an MQTT broker, store numeric readings in SQLite,
// serve them over HTTP and chart them. One binary, one database file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var version = "dev"

// Environment variables of earlier versions whose settings now live in the
// database (A11e). They are ignored, with a warning.
var movedEnv = map[string]string{
	"MQTT_BROKER": "broker", "MQTT_CLIENT_ID": "client_id", "MQTT_SUBSCRIBE": "subscribe list",
	"MQTT_EXCLUDE": "exclude list", "MQTT_STORE_RETAINED": "store_retained", "MQMETRY_LISTEN": "listen",
	"MQMETRY_MAX_TOPICS": "max_topics", "MQMETRY_RETAIN_RAW": "retain_raw", "MQMETRY_RETAIN_1M": "tier list",
	"MQMETRY_RETAIN_1H": "tier list", "MQMETRY_FLUSH_EVERY": "flush_every", "MQMETRY_FLUSH_ROWS": "flush_rows",
	"MQMETRY_HTTP_AUTH": "accounts (MQMETRY_AUTH_MODE=on)",
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// loadEnv reads what stays outside the database (A11a): the database path,
// the broker credentials and the auth switch.
func loadEnv(dbPath string) Config {
	c := Config{DBPath: dbPath, Username: env("MQTT_USERNAME", ""), Password: env("MQTT_PASSWORD", "")}
	switch m := env("MQMETRY_AUTH_MODE", "off"); m {
	case "on":
		c.AuthOn = true
	case "off", "":
	default:
		log.Fatalf("MQMETRY_AUTH_MODE must be on or off, not %q", m)
	}
	for k, where := range movedEnv {
		if _, ok := os.LookupEnv(k); ok {
			log.Printf("WARNING: %s is ignored; this setting is now in the database: mqmetry config (%s)", k, where)
		}
	}
	return c
}

const usage = `usage:
  mqmetry [-db file]                  run the service
  mqmetry config [-db file] ...       view and change settings (mqmetry config for help)
  mqmetry user [-db file] ...         manage accounts (mqmetry user for help)
  mqmetry -version

Environment: MQMETRY_DB (database file, default mqmetry.db), MQTT_USERNAME,
MQTT_PASSWORD, MQMETRY_AUTH_MODE (on or off). Every other setting is in the
database: see mqmetry config list.
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	sub := ""
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "user" || args[0] == "config") {
		sub, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("mqmetry", flag.ExitOnError)
	dbPath := fs.String("db", env("MQMETRY_DB", "mqmetry.db"), "SQLite database file")
	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() {
		switch sub {
		case "user":
			fmt.Fprint(os.Stderr, userUsage)
		case "config":
			fmt.Fprint(os.Stderr, configUsage)
		default:
			fmt.Fprint(os.Stderr, usage)
		}
	}
	fs.Parse(args)
	switch {
	case *showVersion:
		fmt.Println(version)
		return
	case sub != "":
		run := runUserCmd
		if sub == "config" {
			run = runConfigCmd
		}
		if err := run(*dbPath, fs.Args()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case fs.NArg() > 0:
		fs.Usage()
		os.Exit(2)
	}

	cfg := loadEnv(*dbPath)
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	if err := store.LoadSettings(&cfg); err != nil {
		log.Fatalf("settings: %v (fix with: mqmetry config)", err)
	}
	if err := store.ApplyTiers(cfg.Tiers); err != nil {
		log.Fatalf("tiers: %v", err)
	}
	tierNames := []string{}
	for _, t := range cfg.Tiers {
		tierNames = append(tierNames, t.Name()+" kept "+fmtKeep(t.Keep))
	}
	log.Printf("mqmetry %s starting: broker=%s db=%s listen=%s subscribe=%v exclude=%v raw kept %s, tiers %v",
		version, cfg.Broker, cfg.DBPath, cfg.Listen, cfg.Subscribe, cfg.Exclude, fmtKeep(cfg.RetainRaw), tierNames)
	if len(cfg.Subscribe) == 0 {
		log.Printf("WARNING: no subscriptions; nothing will be recorded (mqmetry config add subscribe '#')")
	}
	if cfg.AuthOn {
		def, err := store.EnsureDefaultAdmin()
		if err != nil {
			log.Fatalf("accounts: %v", err)
		}
		log.Printf("http: accounts on")
		if def {
			log.Printf("WARNING: account %q still has the default password; log in and change it", defaultAdminName)
		}
	} else {
		log.Printf("http: accounts off, every request has full access (set MQMETRY_AUTH_MODE=on to require login)")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hub := NewHub()
	writer := NewWriter(store, cfg.FlushEvery, cfg.FlushRows, cfg.MaxTopics, hub.Broadcast)

	var wg sync.WaitGroup
	wg.Add(2)
	writerCtx, stopWriter := context.WithCancel(context.Background())
	go func() { defer wg.Done(); writer.Run(writerCtx) }()
	go func() { defer wg.Done(); RunMaintenance(ctx, store, cfg) }()

	mq := StartSubscriber(cfg, store, writer)

	srv := &http.Server{Addr: cfg.Listen, Handler: NewAPI(store, hub, cfg.AuthOn), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("shutting down")
	// Order: stop accepting MQTT messages, then drain and flush the writer,
	// so every message the broker handed us is committed before exit.
	mq.Stop()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	hub.Close()
	_ = srv.Shutdown(shutCtx)
	cancel()
	stopWriter()
	wg.Wait()
	if err := store.Close(); err != nil {
		log.Printf("close db: %v", err)
	}
	log.Printf("stopped")
}
