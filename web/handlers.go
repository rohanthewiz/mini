package web

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/element"
	"github.com/rohanthewiz/logger"
	"github.com/rohanthewiz/rweb"
	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/serr"

	"mini/assets"
	"mini/store"
)

// handlers groups the route handlers around their shared dependencies, so
// tests can stand up a handler set against a throwaway store instead of
// package-level state. status is a pointer because it carries a mutex and
// method values copy the receiver at route-registration time; assets is a
// plain value because it is resolved once at construction and never changes.
type handlers struct {
	st     *store.Store
	status *statusCache
	assets pageAssets
}

// rootHandler records the visit, then server-renders the landing page showing
// the running total and the most recent visits. The record is an async
// enqueue (~ns) — the commit happens on the store's batch writer, so the
// page never waits on an fsync. A shed visit (queue full) is logged, not
// surfaced: analytics loss should not fail the page.
//
// HEAD requests land here too (rweb answers them from the GET route) but are
// not counted: they come from uptime monitors and link checkers, not from
// someone looking at the page.
func (h handlers) rootHandler(ctx rweb.Context) error {
	if ctx.Request().Method() != http.MethodHead {
		if err := h.st.RecordVisit(ctx.Request().Path()); err != nil {
			logger.LogErr(err, "recording visit")
		}
	}

	visitCount := h.st.VisitCount()

	recentVisits, err := h.st.RecentVisits(5)
	if err != nil {
		return serr.Wrap(err, "fetching recent visits")
	}

	return ctx.WriteHTML(landingPage(visitCount, recentVisits, h.assets))
}

// statusHandler is the JSON status endpoint. The client script polls it to
// keep the on-page visit counter live — its shape is mirrored by the Status
// interface in assets/app.ts. The body is served from a short-lived cache
// (see statusCache), so the per-request work is a pointer load and a copy.
func (h handlers) statusHandler(ctx rweb.Context) error {
	body, err := h.status.body(h.st.VisitCount)
	if err != nil {
		return serr.Wrap(err, "building status response")
	}

	// ctx.Bytes is the raw-body writer, so the content type WriteJSON would
	// have set has to be set here instead.
	ctx.Response().SetHeader(consts.HeaderContentType, consts.MIMEJSON)
	return ctx.Bytes(body)
}

// statusCacheTTL is how long one serialized /api/status body is reused.
// Every open tab polls the endpoint every 5s, so this collapses N clients'
// polls into at most one marshal per second. The trade is that the reported
// count may trail reality by up to a second — immaterial for a number the
// client only redraws every 5s anyway.
const statusCacheTTL = time.Second

// statusPayload is the /api/status response body. A struct rather than a
// map[string]any: no map allocation, no key sorting inside encoding/json,
// and the wire shape is declared in exactly one place.
type statusPayload struct {
	Response string `json:"response"`
	Env      string `json:"env"`
	Visits   int    `json:"visits"`
}

// statusEntry is one immutable snapshot of the serialized response. Both
// fields are written before the entry is published to the atomic pointer and
// never mutated after, which is what lets readers work without a lock.
type statusEntry struct {
	body    []byte
	expires time.Time
}

// statusCache memoizes the serialized status body for ttl.
//
// Reads are lock-free — an atomic pointer load plus a deadline comparison.
// Refreshes take the mutex and re-check first, so a burst of pollers landing
// together on an expiry does one marshal between them rather than one each
// (the thundering-herd case this endpoint is most exposed to).
//
//	hit  ──> cur.Load ──> unexpired ──> return bytes
//	miss ──> mu.Lock ──> re-check ──> marshal ──> cur.Store ──> return bytes
type statusCache struct {
	cur atomic.Pointer[statusEntry]
	mu  sync.Mutex
	ttl time.Duration
}

// newStatusCache returns an empty cache with the given freshness window. A
// ttl of zero disables caching (every call re-marshals), which is what the
// tests use to exercise the refresh path without sleeping.
func newStatusCache(ttl time.Duration) *statusCache {
	return &statusCache{ttl: ttl}
}

// body returns the cached response bytes, refreshing them if the window has
// passed. The caller must treat the slice as read-only — it is shared by
// every request served from the same entry.
//
// visitCount is taken as a function, not a value, so the count is sampled at
// marshal time under the mutex: a goroutine that stalled on its way in can
// never publish an entry built from a stale reading.
func (c *statusCache) body(visitCount func() int) ([]byte, error) {
	if e := c.cur.Load(); e != nil && time.Now().Before(e.expires) {
		return e.body, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Someone may have refreshed while we waited for the lock.
	if e := c.cur.Load(); e != nil && time.Now().Before(e.expires) {
		return e.body, nil
	}

	body, err := json.Marshal(statusPayload{
		Response: "OK",
		Env:      envName(),
		Visits:   visitCount(), // atomic load — O(1) at any table size
	})
	if err != nil {
		return nil, serr.Wrap(err, "marshalling status payload")
	}

	c.cur.Store(&statusEntry{body: body, expires: time.Now().Add(c.ttl)})
	return body, nil
}

// The two cache policies an asset can be served under. Which one applies is a
// property of the *URL*, not of the asset:
//
//   - A URL carrying the current fingerprint (/assets/<fp>/app.css) names one
//     exact build, so it can never return different bytes. It is safe to
//     cache for a year and never revalidate — "immutable" tells the browser
//     to skip the conditional request even on a manual reload.
//   - A URL carrying any other fingerprint is a client from a previous build.
//     It gets the current bytes (see serveAsset) but must not cache them
//     under this URL, so "no-cache" — which does not mean "do not store", but
//     "store it, and revalidate before reuse", settled by a header-only 304.
const (
	assetRevalidateCC = "no-cache"
	assetImmutableCC  = "public, max-age=31536000, immutable" // one year
)

// assetVersionParam is the path parameter carrying the fingerprint.
const assetVersionParam = "v"

// serveAsset writes a compiled asset with its cache headers, answering with
// 304 when the client already holds this version. send is the rweb helper
// that owns the content type (rweb.CSS, rweb.JS), so each asset route stays
// a two-liner.
//
// A request for a *stale* fingerprint still gets the current asset rather
// than a 404: only this build exists in the binary, and a page rendered just
// before a deploy would otherwise load a broken stylesheet. It is served
// under the revalidating policy, so the mismatch corrects itself instead of
// being cached for a year.
func serveAsset(ctx rweb.Context, asset assets.Asset, send func(rweb.Context, string) error) error {
	res := ctx.Response()

	// One comparison separates a client on this build from one on any other.
	cacheControl := assetRevalidateCC
	if ctx.Request().Param(assetVersionParam) == asset.Fingerprint {
		cacheControl = assetImmutableCC
	}

	res.SetHeader(consts.HeaderCacheControl, cacheControl)
	res.SetHeader(consts.HeaderETag, asset.ETag)

	if etagMatches(ctx.Request().Header(consts.HeaderIfNoneMatch), asset.ETag) {
		// A 304 carries no body and no content type — the validators set
		// above are the entire response.
		ctx.SetStatus(http.StatusNotModified)
		return nil
	}

	return send(ctx, asset.Body)
}

// etagMatches reports whether an If-None-Match header covers etag. Per RFC
// 9110 the value is a comma-separated list, "*" matches any current
// representation, and entries may carry a weak "W/" prefix. Conditional GETs
// use the weak comparison function, so the prefix is stripped rather than
// treated as part of the tag.
func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}

	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		if strings.TrimPrefix(strings.TrimSpace(candidate), "W/") == etag {
			return true
		}
	}
	return false
}

// cssHandler serves the stylesheet compiled from styles.styl. Compilation and
// hashing both happen once per process (see assets package), so a cache hit
// here is a header write and a comparison.
func cssHandler(ctx rweb.Context) error {
	asset, err := assets.CSS()
	if err != nil {
		return serr.Wrap(err, "getting compiled CSS")
	}
	return serveAsset(ctx, asset, rweb.CSS)
}

// jsHandler serves the minified client script transpiled from app.ts.
func jsHandler(ctx rweb.Context) error {
	asset, err := assets.JS()
	if err != nil {
		return serr.Wrap(err, "getting compiled JS")
	}
	return serveAsset(ctx, asset, rweb.JS)
}

// faviconHandler serves the site icon. rweb has no helper for SVG, so the send
// function sets the content type itself.
func faviconHandler(ctx rweb.Context) error {
	return serveAsset(ctx, assets.Favicon(), func(ctx rweb.Context, body string) error {
		ctx.Response().SetHeader(consts.HeaderContentType, consts.MIMESVG)
		return ctx.WriteString(body)
	})
}

// envName reports the deployment environment, defaulting to "dev" so the page
// always has something meaningful to display.
func envName() string {
	if env := os.Getenv("ENV"); env != "" {
		return env
	}
	return "dev"
}

// pageAssets carries the fingerprinted asset URLs into the template. They are
// passed in rather than read inside landingPage so the render stays a pure
// function of its inputs.
type pageAssets struct {
	CSSURL  string
	JSURL   string
	IconURL string
}

// assetURLs resolves the fingerprinted URLs for this build. Called once at
// server construction, not per request: the compiled output cannot change for
// the life of the process, so neither can these.
//
// There is no fallback URL to offer on a compile failure — every asset route
// is fingerprinted, and the fingerprint comes from output that does not
// exist. The case is unreachable in production anyway (main() pre-warms both
// assets and exits on error), and if it were reached the asset routes would
// be failing too. The caller logs and carries on with empty URLs.
func assetURLs() (pageAssets, error) {
	css, err := assets.CSS()
	if err != nil {
		return pageAssets{}, serr.Wrap(err, "getting compiled CSS")
	}
	js, err := assets.JS()
	if err != nil {
		return pageAssets{}, serr.Wrap(err, "getting compiled JS")
	}

	return pageAssets{CSSURL: css.URL, JSURL: js.URL, IconURL: assets.Favicon().URL}, nil
}

// landingPage builds the full HTML document with element. The builder comes
// from the pool since this runs per-request on the hottest route.
func landingPage(visitCount int, recentVisits []store.Visit, pa pageAssets) string {
	b := element.AcquireBuilder()
	defer element.ReleaseBuilder(b)

	// lang tells screen readers which pronunciation rules to use, and browsers
	// whether to offer a translation.
	b.Html("lang", "en").R(
		b.Head().R(
			b.Meta("charset", "utf-8"),
			b.Meta("name", "viewport", "content", "width=device-width, initial-scale=1"),
			b.Title().T("mini"),
			// Fingerprinted URLs: a new build changes the path, so the
			// browser fetches the new bytes without any cache busting of ours.
			b.Link("rel", "stylesheet", "href", pa.CSSURL),
			// Naming the icon also stops browsers asking for /favicon.ico,
			// which does not exist.
			b.Link("rel", "icon", "type", consts.MIMESVG, "href", pa.IconURL),
			// defer: execute after parse, so the script can touch the DOM
			// immediately without a DOMContentLoaded listener.
			b.Script("src", pa.JSURL, "defer", "defer").R(),
		),
		b.Body().R(
			b.H1().T("mini"),
			b.DivClass("stats").R(
				b.DivClass("stat").R(
					// id targeted by app.ts, which live-updates the number
					// from /api/status.
					b.DivClass("num", "id", "live-visits").F("%d", visitCount),
					b.DivClass("label").T("visits"),
				),
				b.DivClass("stat").R(
					b.DivClass("num").T(envName()),
					b.DivClass("label").T("environment"),
				),
			),
			b.TableClass("visits").R(
				b.THead().R(
					b.Tr().R(
						b.Th().T("#"),
						b.Th().T("When (UTC)"),
						b.Th().T("Path"),
					),
				),
				b.TBody().R(
					element.ForEach(recentVisits, func(v store.Visit) {
						b.Tr().R(
							b.Td().F("%d", v.ID),
							b.Td().T(v.At.Format("2006-01-02 15:04:05")),
							// TE escapes; T would not. The path comes from the
							// request, so as raw HTML it would be stored XSS
							// as soon as a route with free-form paths records
							// visits.
							b.Td().TE(v.Path),
						)
					}),
				),
			),
		),
	)

	return b.String()
}
