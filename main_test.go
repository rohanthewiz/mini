package main

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"mini/store"
)

// runMainEnv makes the test binary behave as the app. What these tests cover
// (exit codes, signals, the order main tears things down in) belongs to a
// whole process, so they start one: this same binary, re-executed.
const runMainEnv = "MINI_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		main() // exits the process
		return
	}
	os.Exit(m.Run())
}

// startApp runs the app as a child process listening on addr's port.
func startApp(t *testing.T, addr, dbPath string) *exec.Cmd {
	t.Helper()

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("splitting %s: %v", addr, err)
	}

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "PORT="+port, "DB_PATH="+dbPath)
	// t.Output only shows up if the test fails, where it is the diagnostic.
	cmd.Stdout, cmd.Stderr = t.Output(), t.Output()
	if err = cmd.Start(); err != nil {
		t.Fatalf("starting app: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() }) // no-op once it has exited
	return cmd
}

// waitExit returns the app's exit code, failing the test if it is still
// running after limit.
func waitExit(t *testing.T, cmd *exec.Cmd, limit time.Duration) int {
	t.Helper()

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case err := <-exited:
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			t.Fatalf("waiting for app: %v", err)
		}
		return cmd.ProcessState.ExitCode()
	case <-time.After(limit):
		t.Fatalf("app still running after %v", limit)
		return 0
	}
}

// eventually polls cond, failing the test if it stays false.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// freeAddr reserves a free loopback port, then releases it for the app.
func freeAddr(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	return l.Addr().String()
}

// waitHealthy waits for the app at addr to answer its health check.
func waitHealthy(t *testing.T, addr string) {
	t.Helper()

	eventually(t, "app to answer /health", func() bool {
		resp, err := http.Get("http://" + addr + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

// TestExitsWhenPortIsTaken: a server that cannot bind must end the process
// with a failure code, so that whatever supervises it notices. It used to log
// the error and stay up, serving nothing.
func TestExitsWhenPortIsTaken(t *testing.T) {
	// All interfaces, as the app does; a loopback-only listener would not
	// conflict with it on every platform.
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()

	app := startApp(t, l.Addr().String(), filepath.Join(t.TempDir(), "test.db"))
	if code := waitExit(t, app, 15*time.Second); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}

// TestSIGTERMDrainsThenClosesStore sends SIGTERM while a request is half
// received, then completes it. The request must be answered, and its visit
// must be in the database afterwards. That takes the right order: drain the
// server first, close the store second.
//
//	client: "GET / HTTP/1.1\r\n" ────────────────> "Host: ...\r\n\r\n" ─> 200
//	app:                          SIGTERM, drain ........................ close store
func TestSIGTERMDrainsThenClosesStore(t *testing.T) {
	addr := freeAddr(t)
	dbPath := filepath.Join(t.TempDir(), "test.db")
	app := startApp(t, addr, dbPath)
	waitHealthy(t, addr)

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	if _, err = io.WriteString(conn, "GET / HTTP/1.1\r\n"); err != nil {
		t.Fatalf("sending request line: %v", err)
	}
	// The request counts as in progress once the server has read its first
	// bytes, and nothing visible from outside says when that is.
	time.Sleep(500 * time.Millisecond)

	if err = app.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	eventually(t, "app to stop accepting connections", func() bool {
		c, dialErr := net.Dial("tcp", addr)
		if dialErr != nil {
			return true
		}
		_ = c.Close()
		return false
	})

	if _, err = io.WriteString(conn, "Host: "+addr+"\r\n\r\n"); err != nil {
		t.Fatalf("completing request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("request in progress was dropped at shutdown: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if code := waitExit(t, app, 15*time.Second); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	st, err := store.Open(dbPath, store.KeepAll)
	if err != nil {
		t.Fatalf("reopening store: %v", err)
	}
	defer st.Close()
	if count := st.VisitCount(); count != 1 {
		t.Fatalf("visits on disk = %d, want 1", count)
	}
}

// TestMaxVisitsFromEnv: unset means the default, and anything that is not a
// whole number of visits is refused rather than replaced by it.
func TestMaxVisitsFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{
		{"", defaultMaxVisits, true},
		{"0", store.KeepAll, true},
		{"250", 250, true},
		{"-1", 0, false},
		{"1e6", 0, false},
		{"100,000", 0, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("MAX_VISITS", tc.raw)

			got, err := maxVisitsFromEnv()
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok = %v", err, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// TestInvalidMaxVisitsExits: the app refuses to start on a bad cap, and does so
// before it opens the database, let alone prunes it.
func TestInvalidMaxVisitsExits(t *testing.T) {
	t.Setenv("MAX_VISITS", "lots") // the app inherits it
	dbPath := filepath.Join(t.TempDir(), "test.db")

	app := startApp(t, "127.0.0.1:0", dbPath)
	if code := waitExit(t, app, 15*time.Second); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database was touched despite the invalid cap: %v", err)
	}
}

// TestMaxVisitsReachesStore checks the wiring: MAX_VISITS caps what the running
// app leaves on disk, while the total still covers every visit.
func TestMaxVisitsReachesStore(t *testing.T) {
	t.Setenv("MAX_VISITS", "2")
	addr := freeAddr(t)
	dbPath := filepath.Join(t.TempDir(), "test.db")

	app := startApp(t, addr, dbPath)
	waitHealthy(t, addr)
	for range 5 {
		resp, err := http.Get("http://" + addr + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		_ = resp.Body.Close()
	}
	if err := app.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	if code := waitExit(t, app, 15*time.Second); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	st, err := store.Open(dbPath, store.KeepAll)
	if err != nil {
		t.Fatalf("reopening store: %v", err)
	}
	defer st.Close()
	rows, err := st.RecentVisits(10)
	if err != nil {
		t.Fatalf("recent visits: %v", err)
	}
	if len(rows) != 2 || st.VisitCount() != 5 {
		t.Fatalf("rows = %d, count = %d; want 2 and 5", len(rows), st.VisitCount())
	}
}
