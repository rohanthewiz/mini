package web

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rohanthewiz/rweb"

	"mini/store"
)

// startTestServer spins up the full route table on a random port, backed by a
// throwaway bytdb file in a temp dir, and returns the server's base URL along
// with the store so callers (benchmarks especially) can seed data directly.
// testing.TB lets both tests and benchmarks share it; opts tune the engine
// (benchmarks pass bytdb.WithSyncNever() to make seeding cheap).
func startTestServer(t testing.TB, opts ...store.Option) (baseURL string, st *store.Store) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"), store.KeepAll, opts...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Tests keep per-request logging (it is only surfaced when a test fails,
	// where it is exactly the diagnostic you want); benchmarks turn it off,
	// since a log line per request would bury the ns/op lines and add its own
	// cost to them.
	_, isBench := t.(*testing.B)

	ready := make(chan struct{}, 1)
	s := newServer(rweb.ServerOptions{
		Address:   ":0",
		ReadyChan: ready,
		Verbose:   !isBench,
	}, st)

	go func() {
		if err := s.Run(); err != nil {
			t.Logf("server.Run returned: %v", err)
		}
	}()

	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not become ready in time")
	}

	return "http://" + s.GetListenAddr(), st
}

// get fetches a URL and returns the response and body, failing the test on
// transport errors.
func get(t testing.TB, url string) (*http.Response, string) {
	t.Helper()

	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of %s: %v", url, err)
	}
	return resp, string(body)
}

func TestHealthEndpoint(t *testing.T) {
	base, _ := startTestServer(t)

	resp, body := get(t, base+"/health")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if body != "ok" {
		t.Fatalf("body = %q, want %q", body, "ok")
	}
}

func TestRootEndpoint(t *testing.T) {
	base, _ := startTestServer(t)

	// Each GET / records a visit, so the second view must show a count of 2 —
	// this exercises the whole loop: handler -> bytdb insert -> scan -> HTML.
	get(t, base+"/")
	resp, body := get(t, base+"/")

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// Attribute order within a tag is not guaranteed, so match with a regex.
	if !regexp.MustCompile(`id="live-visits"[^>]*>2<`).MatchString(body) {
		t.Fatalf("page does not show a visit count of 2; body:\n%s", body)
	}
	// The page must reference the *fingerprinted* URLs — that is what makes
	// the year-long immutable cache safe, so a regression to the bare paths
	// has to fail here.
	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}
	for _, url := range []string{pa.CSSURL, pa.JSURL, pa.IconURL} {
		if !strings.Contains(body, url) {
			t.Fatalf("page does not reference fingerprinted asset %s; body:\n%s", url, body)
		}
	}
	if !strings.Contains(body, `<html lang="en">`) {
		t.Fatalf("page does not declare its language; body:\n%s", body)
	}
}

func TestStatusEndpoint(t *testing.T) {
	base, _ := startTestServer(t)

	// One page view first, so the visits field has something to report.
	get(t, base+"/")

	resp, body := get(t, base+"/api/status")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// The cached path writes raw bytes, so it has to set this itself — where
	// rweb's WriteJSON used to do it.
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if payload["response"] != "OK" {
		t.Fatalf(`payload["response"] = %v, want "OK"`, payload["response"])
	}
	// JSON numbers decode as float64.
	if payload["visits"] != float64(1) {
		t.Fatalf(`payload["visits"] = %v, want 1`, payload["visits"])
	}
}

// TestStatusCacheReusesBodyWithinTTL pins the point of the cache: a changed
// visit count is *not* reflected until the window passes. Uses an
// effectively-infinite TTL rather than a sleep, so the assertion cannot flake
// on a loaded machine.
func TestStatusCacheReusesBodyWithinTTL(t *testing.T) {
	c := newStatusCache(time.Hour)

	count := 1
	first, err := c.body(func() int { return count })
	if err != nil {
		t.Fatalf("first body: %v", err)
	}
	if !strings.Contains(string(first), `"visits":1`) {
		t.Fatalf("first body = %s, want visits 1", first)
	}

	count = 99
	second, err := c.body(func() int { return count })
	if err != nil {
		t.Fatalf("second body: %v", err)
	}
	if string(second) != string(first) {
		t.Fatalf("body refreshed inside the TTL: %s -> %s", first, second)
	}
}

// TestStatusCacheRefreshesAfterTTL exercises the other branch. A zero TTL
// expires every entry the instant it is stored, so the refresh is forced
// deterministically — again, no sleeping.
func TestStatusCacheRefreshesAfterTTL(t *testing.T) {
	c := newStatusCache(0)

	count := 1
	if _, err := c.body(func() int { return count }); err != nil {
		t.Fatalf("first body: %v", err)
	}

	count = 99
	second, err := c.body(func() int { return count })
	if err != nil {
		t.Fatalf("second body: %v", err)
	}
	if !strings.Contains(string(second), `"visits":99`) {
		t.Fatalf("second body = %s, want visits 99", second)
	}
}

// getConditional issues a GET carrying If-None-Match, which the plain get
// helper cannot do.
func getConditional(t *testing.T, url, ifNoneMatch string) (*http.Response, string) {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build request for %s: %v", url, err)
	}
	req.Header.Set("If-None-Match", ifNoneMatch)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body of %s: %v", url, err)
	}
	return resp, string(body)
}

// TestAssetConditionalRequest walks the round trip a returning browser makes:
// fetch, remember the ETag, re-request with it, get a body-less 304. A stale
// tag must still get the full asset.
func TestAssetConditionalRequest(t *testing.T) {
	base, _ := startTestServer(t)

	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}

	for _, path := range []string{pa.CSSURL, pa.JSURL, pa.IconURL} {
		first, full := get(t, base+path)
		etag := first.Header.Get("ETag")
		if etag == "" {
			t.Fatalf("%s: no ETag on first response", path)
		}

		second, body := getConditional(t, base+path, etag)
		if second.StatusCode != http.StatusNotModified {
			t.Fatalf("%s: conditional status = %d, want 304", path, second.StatusCode)
		}
		if body != "" {
			t.Fatalf("%s: 304 carried a %d-byte body", path, len(body))
		}
		// The validator has to come back on the 304 too, or the client has
		// nothing to revalidate with next time.
		if got := second.Header.Get("ETag"); got != etag {
			t.Fatalf("%s: 304 ETag = %q, want %q", path, got, etag)
		}

		stale, body := getConditional(t, base+path, `"0000000000000000"`)
		if stale.StatusCode != http.StatusOK {
			t.Fatalf("%s: stale-tag status = %d, want 200", path, stale.StatusCode)
		}
		if body != full {
			t.Fatalf("%s: stale-tag body differs from the unconditional body", path)
		}
	}
}

// TestFingerprintedAssetURLs checks the payoff of fingerprinting: the URLs
// the page actually references serve the asset under the year-long immutable
// policy, which is only safe because the path names one exact build.
func TestFingerprintedAssetURLs(t *testing.T) {
	base, _ := startTestServer(t)

	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}

	for _, url := range []string{pa.CSSURL, pa.JSURL, pa.IconURL} {
		resp, body := get(t, base+url)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", url, resp.StatusCode)
		}
		if body == "" {
			t.Fatalf("%s: empty body", url)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != assetImmutableCC {
			t.Fatalf("%s: cache-control = %q, want %q", url, cc, assetImmutableCC)
		}
	}
}

// TestStaleFingerprintServesCurrentAsset covers the deploy window: a page
// rendered by the previous build asks for a fingerprint this binary does not
// have. It must still get the current asset — 404 would break the page — and
// under the revalidating policy, so the mismatch cannot be cached for a year.
func TestStaleFingerprintServesCurrentAsset(t *testing.T) {
	base, _ := startTestServer(t)

	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}
	_, current := get(t, base+pa.CSSURL)

	resp, body := get(t, base+"/assets/deadbeefdeadbeef/app.css")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stale fingerprint status = %d, want 200", resp.StatusCode)
	}
	if body != current {
		t.Fatal("stale fingerprint did not serve the current stylesheet")
	}
	if cc := resp.Header.Get("Cache-Control"); cc != assetRevalidateCC {
		t.Fatalf("stale fingerprint cache-control = %q, want %q", cc, assetRevalidateCC)
	}
}

// TestUnversionedAssetPathsAreGone pins the retirement of the bare routes.
// They served the same bytes under a second cache policy; now that nothing
// references them, the only way to reach an asset is by fingerprint.
func TestUnversionedAssetPathsAreGone(t *testing.T) {
	base, _ := startTestServer(t)

	for _, path := range []string{"/assets/app.css", "/assets/app.js", "/assets/favicon.svg"} {
		resp, _ := get(t, base+path)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status = %d, want 404", path, resp.StatusCode)
		}
	}
}

// TestETagMatches covers the If-None-Match parsing rules that a real browser
// or proxy can exercise but the happy-path test above never will.
func TestETagMatches(t *testing.T) {
	const etag = `"abc123"`

	cases := []struct {
		name        string
		ifNoneMatch string
		want        bool
	}{
		{"absent", "", false},
		{"exact", `"abc123"`, true},
		{"wildcard", "*", true},
		{"weak prefix", `W/"abc123"`, true},
		{"list containing it", `"other", "abc123"`, true},
		{"list without it", `"other", "another"`, false},
		{"different tag", `"abc124"`, false},
		{"unquoted", "abc123", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := etagMatches(tc.ifNoneMatch, etag); got != tc.want {
				t.Fatalf("etagMatches(%q, %q) = %v, want %v",
					tc.ifNoneMatch, etag, got, tc.want)
			}
		})
	}
}

func TestAssetEndpoints(t *testing.T) {
	base, _ := startTestServer(t)

	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}

	resp, body := get(t, base+pa.CSSURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("css status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Fatalf("css content-type = %q, want text/css", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != assetImmutableCC {
		t.Fatalf("css cache-control = %q, want %q", cc, assetImmutableCC)
	}
	if etag := resp.Header.Get("ETag"); etag == "" {
		t.Fatal("css response carries no ETag")
	}
	// Spot-check that Stylus actually compiled: the accent variable #0af
	// should appear as a resolved color value, not as a variable name.
	if !strings.Contains(body, "#0af") && !strings.Contains(body, "#00aaff") {
		t.Fatalf("compiled CSS missing accent color; got:\n%s", body)
	}

	resp, body = get(t, base+pa.JSURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("js status = %d, want 200", resp.StatusCode)
	}
	if etag := resp.Header.Get("ETag"); etag == "" {
		t.Fatal("js response carries no ETag")
	}
	if !strings.Contains(body, "/api/status") {
		t.Fatalf("minified JS missing the status endpoint reference; got:\n%s", body)
	}
	// Minified output must not retain TypeScript syntax.
	if strings.Contains(body, "interface ") || strings.Contains(body, ": Promise<") {
		t.Fatalf("JS still contains TypeScript syntax; got:\n%s", body)
	}

	resp, _ = get(t, base+pa.IconURL)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("icon status = %d, want 200", resp.StatusCode)
	}
	// Exact, because nosniff makes the browser take it at its word.
	if ct := resp.Header.Get("Content-Type"); ct != "image/svg+xml" {
		t.Fatalf("icon content-type = %q, want image/svg+xml", ct)
	}
}

// TestSecurityHeaders: every response carries the headers, whatever produced
// it, including a 404 that no handler of ours ran for.
func TestSecurityHeaders(t *testing.T) {
	base, _ := startTestServer(t)

	pa, err := assetURLs()
	if err != nil {
		t.Fatalf("resolving asset URLs: %v", err)
	}

	for path, status := range map[string]int{
		"/":           http.StatusOK,
		"/health":     http.StatusOK,
		"/api/status": http.StatusOK,
		pa.JSURL:      http.StatusOK,
		"/no-such":    http.StatusNotFound,
	} {
		resp, _ := get(t, base+path)
		if resp.StatusCode != status {
			t.Errorf("%s: status = %d, want %d", path, resp.StatusCode, status)
		}
		for name, want := range map[string]string{
			"Content-Security-Policy": contentSecurityPolicy,
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "same-origin",
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", path, name, got, want)
			}
		}
	}
}

// TestHeadIsNotAVisit: rweb answers HEAD from the GET route, so without a
// check in the handler every uptime probe would raise the visit count.
func TestHeadIsNotAVisit(t *testing.T) {
	base, st := startTestServer(t)

	resp, err := http.Head(base + "/")
	if err != nil {
		t.Fatalf("HEAD /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if count := st.VisitCount(); count != 0 {
		t.Fatalf("visit count after HEAD = %d, want 0", count)
	}
}

// TestLandingPageEscapesPath: a visit's path is request data, so it must reach
// the page as text. No current route can record such a path; this is for the
// next one that can.
func TestLandingPageEscapesPath(t *testing.T) {
	page := landingPage(1, []store.Visit{{ID: 1, Path: "/<script>alert(1)</script>"}}, pageAssets{})

	if strings.Contains(page, "<script>alert") {
		t.Fatalf("path rendered as markup:\n%s", page)
	}
	if !strings.Contains(page, "/&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("escaped path missing from page:\n%s", page)
	}
}

// TestShutdownWaitsForRequests holds a request open in its handler across a
// Shutdown. Run must return as soon as the shutdown begins, and Shutdown only
// once the request has been answered: main closes the store on the strength
// of that.
func TestShutdownWaitsForRequests(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"), store.KeepAll)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ready := make(chan struct{}, 1)
	srv := &Server{
		rw:   newServer(rweb.ServerOptions{ReadyChan: ready}, st),
		addr: "127.0.0.1:0",
	}
	started, release := make(chan struct{}), make(chan struct{})
	srv.rw.Get("/slow", func(ctx rweb.Context) error {
		close(started)
		<-release
		return ctx.WriteString("finished")
	})

	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run() }()
	await(t, "server to be ready", ready)

	// Not the get helper: it calls t.Fatal, which only the test's own
	// goroutine may do.
	type result struct {
		body string
		err  error
	}
	answered := make(chan result, 1)
	go func() {
		resp, getErr := http.Get("http://" + srv.rw.GetListenAddr() + "/slow")
		if getErr != nil {
			answered <- result{err: getErr}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		answered <- result{string(body), readErr}
	}()
	await(t, "request to reach its handler", started)

	shutErr := make(chan error, 1)
	go func() { shutErr <- srv.Shutdown(10 * time.Second) }()

	if err = await(t, "Run to return", runErr); err != nil {
		t.Fatalf("Run() = %v, want nil after Shutdown", err)
	}
	select {
	case err = <-shutErr:
		t.Fatalf("Shutdown returned (%v) with a request still in progress", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	if got := await(t, "response", answered); got.err != nil || got.body != "finished" {
		t.Fatalf("request in progress got body %q, error %v", got.body, got.err)
	}
	if err = await(t, "Shutdown to return", shutErr); err != nil {
		t.Fatalf("Shutdown() = %v, want nil", err)
	}
}

// await receives from ch, failing the test rather than hanging it.
func await[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}
