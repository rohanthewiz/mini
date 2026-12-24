package shutdown

import (
	"errors"
	"slices"
	"testing"
	"time"
)

// resetHooks isolates a test from the package-level registry.
func resetHooks(t *testing.T) {
	t.Helper()
	hooks.Hooks = nil
	t.Cleanup(func() { hooks.Hooks = nil })
}

// TestHooksRunInReverseOrder pins the ordering main depends on: the server,
// registered after the store, must have drained before the store closes. The
// first hook to run also fails, which must not keep the next from running.
func TestHooksRunInReverseOrder(t *testing.T) {
	resetHooks(t)

	// No lock around ran: hooks are sequential, and -race would report it if
	// they ever went back to running concurrently.
	var ran []string
	RegisterHook("store", func(time.Duration) error {
		ran = append(ran, "store")
		return nil
	})
	RegisterHook("server", func(time.Duration) error {
		time.Sleep(20 * time.Millisecond) // a drain that takes a while
		ran = append(ran, "server")
		return errors.New("drain timed out")
	})

	runHooks(time.Now().Add(time.Second))

	if want := []string{"server", "store"}; !slices.Equal(ran, want) {
		t.Fatalf("hooks ran in order %v, want %v", ran, want)
	}
}

// TestTriggerRunsHooks covers the shutdown that no signal started, and that
// asking twice is harmless.
func TestTriggerRunsHooks(t *testing.T) {
	resetHooks(t)
	t.Setenv("SHUTDOWN", "") // setShutdown writes it; restore it afterwards

	var budget time.Duration
	RegisterHook("probe", func(d time.Duration) error {
		budget = d
		return nil
	})

	Trigger("first")
	Trigger("second") // must not block

	done := make(chan struct{})
	InitShutdownService(done)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Trigger did not lead to a shutdown")
	}

	if budget <= 0 || budget > gracePeriod {
		t.Fatalf("hook was given %v, want something within (0, %v]", budget, gracePeriod)
	}
	if !CheckShutdown() {
		t.Fatal("CheckShutdown() = false after a shutdown")
	}
}
