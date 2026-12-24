// Package main is the entry point for the application.
package main

import (
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/logger"
	"github.com/rohanthewiz/serr"

	"mini/assets"
	"mini/shutdown"
	"mini/store"
	"mini/web"
)

// BuildNumber identifies the build. The Dockerfile sets it at link time
// (-X main.BuildNumber=...); a plain `go run .` leaves the default.
var BuildNumber = "dev"

// defaultMaxVisits is how many visits the store keeps unless MAX_VISITS says
// otherwise. The page lists only the newest five, so the rest is history for
// whoever queries the file: enough to be useful, a few MB of live data.
const defaultMaxVisits = 100_000

func main() {
	logger.Info("Starting mini", "build", BuildNumber)

	// Pre-compile the embedded front-end sources. They cannot change at
	// runtime, so a compile error is a build defect — surface it here at
	// startup rather than as a 500 on the first request.
	if _, err := assets.CSS(); err != nil {
		logger.LogErr(err, "failed to compile styles.styl")
		os.Exit(1)
	}
	if _, err := assets.JS(); err != nil {
		logger.LogErr(err, "failed to compile app.ts")
		os.Exit(1)
	}

	dbPath := os.Getenv("DB_PATH")
	if dbPath == "" {
		dbPath = "mini.db"
	}

	maxVisits, err := maxVisitsFromEnv()
	if err != nil {
		logger.LogErr(err, "invalid configuration")
		os.Exit(1)
	}

	st, err := store.Open(dbPath, maxVisits)
	if err != nil {
		logger.LogErr(err, "failed to open store", "path", dbPath)
		os.Exit(1)
	}
	srv := web.NewServer(st)

	// Hooks run in reverse order of registration, so the server stops first
	// and requests in progress finish against an open store. Only then does
	// the store commit what they queued and close.
	shutdown.RegisterHook("bytdb store", func(_ time.Duration) error {
		return st.Close()
	})
	shutdown.RegisterHook("web server", srv.Shutdown)

	done := make(chan struct{})
	shutdown.InitShutdownService(done)

	// The server runs beside main rather than in it, because done is the only
	// signal that everything is finished: Run returns as soon as a shutdown
	// begins, before requests have drained and the store has closed.
	//
	//	signal ─────────────┐
	//	                    ├─> hooks: drain server ─> close store ─> done
	//	Run fails ─> Trigger┘
	//
	// Without the Trigger, a server that failed to start (port in use) would
	// leave the process waiting on done forever, up but serving nothing.
	var exitCode atomic.Int32
	go func() {
		if err := srv.Run(); err != nil {
			logger.LogErr(err, "web server stopped")
			exitCode.Store(1) // before Trigger, so it is set once done closes
			shutdown.Trigger("web server stopped")
		}
	}()

	<-done
	fmt.Println("App exited")
	os.Exit(int(exitCode.Load()))
}

// maxVisitsFromEnv reads MAX_VISITS, the number of visits to keep (0 keeps all).
//
// A value that does not parse is an error rather than a fallback to the
// default: the setting decides what gets deleted, so a typo in a higher cap
// must not quietly prune down to the default one.
func maxVisitsFromEnv() (int, error) {
	raw := os.Getenv("MAX_VISITS")
	if raw == "" {
		return defaultMaxVisits, nil
	}

	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, serr.New("MAX_VISITS must be a whole number, 0 or more", "value", raw)
	}
	return n, nil
}
