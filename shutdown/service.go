package shutdown

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/rohanthewiz/logger"
)

// gracePeriod bounds the whole shutdown, not each hook: hooks run one after
// another and share it.
const gracePeriod = 15 * time.Second

// HookFunc is one shutdown step. duration is what is left of the grace period
// when the hook starts, so a hook that waits on something can bound the wait.
type HookFunc func(duration time.Duration) error

type Hook struct {
	Name string
	Fn   HookFunc
}

type shutdownHooks struct {
	Hooks []Hook
	lock  sync.Mutex
}

var hooks shutdownHooks

// trigger carries a shutdown request that did not come from a signal. One slot
// is enough: the first request starts the shutdown and later ones add nothing.
var trigger = make(chan string, 1)

// RegisterHook registers a function to run during graceful shutdown.
//
// Hooks run one at a time in reverse order of registration, as defers do.
// Register a resource right after opening it and the order comes out right:
// whatever was opened later, and so may depend on it, is stopped first.
//
//	register:  store ──> web server
//	shut down: web server (drains requests) ──> store (closes)
//
// They used to run concurrently, which closed the store while requests were
// still using it.
func RegisterHook(name string, fn HookFunc) {
	hooks.lock.Lock()
	defer hooks.lock.Unlock()
	hooks.Hooks = append(hooks.Hooks, Hook{name, fn})
	fmt.Printf("Registered shutdown hook: #%d - %s\n", len(hooks.Hooks), name)
}

// Trigger starts a graceful shutdown without a signal, for a failure the
// process cannot continue from (the web server losing its listener, say). It
// takes the same path a SIGTERM does, so hooks still run. It never blocks.
func Trigger(reason string) {
	select {
	case trigger <- reason:
	default: // a shutdown has already been requested
	}
}

// InitShutdownService waits in the background for SIGINT, SIGTERM or a Trigger
// call, then runs the registered hooks. It closes the provided done channel
// after all hooks complete (or grace period elapses).
//
// Call it once the hooks are registered: until then a signal gets the default
// handling and simply ends the process, which is right while there is nothing
// to clean up yet.
func InitShutdownService(done chan struct{}) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		defer close(done)

		select {
		case sig := <-sigChan:
			log.Printf("Received shutdown signal: %v", sig)
		case reason := <-trigger:
			log.Printf("Shutdown requested: %s", reason)
		}
		// Hand signals back to the runtime, so a second Ctrl-C ends the
		// process at once instead of being swallowed while hooks run.
		signal.Stop(sigChan)
		setShutdown()

		// The hooks get their own goroutine so that one that hangs costs the
		// grace period and no more.
		hooksDone := make(chan struct{})
		go func() {
			defer close(hooksDone)
			runHooks(time.Now().Add(gracePeriod))
		}()

		select {
		case <-hooksDone:
		case <-time.After(gracePeriod):
			log.Printf("Shutdown hooks timed out after %v", gracePeriod)
		}
		log.Println("Shutdown service done")
	}()
}

// runHooks runs every hook, last registered first, giving each the time left
// until deadline. A failing hook is logged and does not stop the ones after
// it: a server that drained badly is no reason to leave the store open.
func runHooks(deadline time.Time) {
	// Work on a copy so the lock is not held while hooks run.
	hooks.lock.Lock()
	pending := slices.Clone(hooks.Hooks)
	hooks.lock.Unlock()

	log.Printf("Shutting down %d hooks (grace period is: %s)", len(pending), gracePeriod)

	for i, h := range slices.Backward(pending) {
		if err := h.Fn(time.Until(deadline)); err != nil {
			logger.LogErr(err, "shutdown hook failed", "hook", h.Name)
			continue
		}
		log.Printf("Shutdown hook #%d - %s completed", i+1, h.Name)
	}
}
