// Package main is the entry point for the application.
package main

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/logger"

	"mini/assets"
	"mini/shutdown"
	"mini/store"
	"mini/web"
)

// BuildNumber identifies the build. The Dockerfile sets it at link time
// (-X main.BuildNumber=...); a plain `go run .` leaves the default.
var BuildNumber = "dev"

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

	st, err := store.Open(dbPath)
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
