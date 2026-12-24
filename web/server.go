package web

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"github.com/rohanthewiz/logger"
	"github.com/rohanthewiz/rweb"
	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/serr"

	"mini/store"
)

const defaultPort = "8000"

// drainTimeout is how long Shutdown lets requests in progress finish. It stays
// under the 10s `docker stop` allows before SIGKILL, so that the store still
// has time to commit and close afterwards.
const drainTimeout = 8 * time.Second

// Server is the app's HTTP server: the configured rweb server plus the address
// it listens on.
//
// It uses rweb's Serve and Shutdown rather than its Run. Run handles SIGTERM
// itself, and so does the shutdown package; with both listening, neither could
// make the store wait for the server. This way the shutdown package is the
// only one that handles signals, and it decides the order.
type Server struct {
	rw   *rweb.Server
	addr string
}

// NewServer builds the HTTP server against the given store, listening on PORT.
// Nothing is bound until Run.
func NewServer(st *store.Store) *Server {
	port := os.Getenv("PORT")
	if port == "" {
		port = defaultPort
	}

	return &Server{
		rw:   newServer(rweb.ServerOptions{Verbose: true}, st),
		addr: ":" + port,
	}
}

// Run listens and serves until Shutdown is called, when it returns nil at once
// (Shutdown is what waits for requests to finish). An error means the server
// is not serving: the port was taken, or the listener failed.
func (s *Server) Run() error {
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		return serr.Wrap(err, "listening on "+s.addr)
	}
	if err = s.rw.Serve(l); !errors.Is(err, rweb.ErrServerClosed) {
		return serr.Wrap(err, "serving on "+s.addr)
	}
	return nil
}

// Shutdown stops accepting connections and waits for requests in progress,
// for drainTimeout or budget, whichever is shorter. Connections still busy
// after that are closed and an error is returned. Its signature is that of a
// shutdown hook.
func (s *Server) Shutdown(budget time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), min(budget, drainTimeout))
	defer cancel()

	if err := s.rw.Shutdown(ctx); err != nil {
		return serr.Wrap(err, "draining requests")
	}
	return nil
}

// contentSecurityPolicy lists everything the page may load or do; the browser
// refuses the rest. It is the second line of defense behind escaping: markup
// that does get injected cannot run a script, submit a form, or call out.
//
// It starts from nothing ('none') and allows this origin back for what the page
// uses, so a new kind of resource (a font, an inline style, a CDN) is blocked
// until it is added here. If something fails to load, look here first.
//
//	script-src, style-src, img-src   app.js, app.css, the icon
//	connect-src                      fetch("/api/status")
//	base-uri, form-action            not covered by default-src; the page has neither
//	frame-ancestors                  not covered either; no site may frame the page
const contentSecurityPolicy = "default-src 'none'; " +
	"script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// securityHeaders is middleware that sets the browser security headers on every
// response. All of them, not only the page: the headers cost nothing elsewhere,
// nosniff matters most on the assets, and a route added later is covered without
// anyone having to remember. They are set before Next, so a handler can still
// replace one.
//
// Strict-Transport-Security is left out on purpose. The app serves plain HTTP,
// where browsers ignore that header; it belongs to whatever terminates TLS.
func securityHeaders(ctx rweb.Context) error {
	res := ctx.Response()
	res.SetHeader(consts.HeaderContentSecurityPolicy, contentSecurityPolicy)
	// Take the declared content type as final instead of guessing from the body.
	res.SetHeader(consts.HeaderXContentTypeOptions, "nosniff")
	// Do not tell other sites which page a visitor came from.
	res.SetHeader(consts.HeaderReferrerPolicy, "same-origin")
	return ctx.Next()
}

// newServer builds a configured rweb server with all routes registered.
// The store is injected (rather than reached for globally) so tests can run
// the full route table against a temp-dir database.
func newServer(opts rweb.ServerOptions, st *store.Store) *rweb.Server {
	s := rweb.NewServer(opts)

	// Request logging rides on the caller's Verbose flag rather than being
	// unconditional: rweb.RequestInfo logs a line per request whatever Verbose
	// says, which under `go test -bench` both buries the ns/op results and
	// adds the cost of logging to them. Benchmarks leave Verbose off (see
	// startTestServer); the real server sets it.
	if opts.Verbose {
		s.Use(rweb.RequestInfo)
	}
	s.Use(securityHeaders)

	// Asset URLs are fixed for the life of the process, so they are resolved
	// here rather than on every render. A failure is logged rather than fatal:
	// main() has already failed fast on a genuine compile error, so reaching
	// this means something stranger, and a server that still answers /health
	// is more diagnosable than one that refuses to start.
	pa, err := assetURLs()
	if err != nil {
		logger.LogErr(err, "resolving fingerprinted asset URLs; page will render without them")
	}

	h := handlers{
		st:     st,
		status: newStatusCache(statusCacheTTL),
		assets: pa,
	}

	// Liveness/readiness probe
	s.Get("/health", func(ctx rweb.Context) error {
		return ctx.WriteString("ok")
	})

	s.Get("/", h.rootHandler)
	s.Get("/api/status", h.statusHandler)

	// Front-end assets: Stylus -> CSS via go-styl and TypeScript -> minified JS
	// via esbuild, both in-process, plus the icon (see the assets package).
	//
	// Fingerprinted paths only. The unversioned ones were dropped once the
	// rendered page stopped referencing them: keeping a second URL for the
	// same bytes meant a second cache policy to reason about, and any client
	// still asking for an old fingerprint is already handled (see
	// serveAsset).
	s.Get("/assets/:"+assetVersionParam+"/app.css", cssHandler)
	s.Get("/assets/:"+assetVersionParam+"/app.js", jsHandler)
	s.Get("/assets/:"+assetVersionParam+"/favicon.svg", faviconHandler)

	return s
}
