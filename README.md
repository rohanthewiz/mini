# mini

[![CI](https://github.com/rohanthewiz/mini/actions/workflows/ci.yml/badge.svg)](https://github.com/rohanthewiz/mini/actions/workflows/ci.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/rohanthewiz/mini)](go.mod)

A small, dependency-light Go web service: [rweb](https://github.com/rohanthewiz/rweb)
for HTTP, [element](https://github.com/rohanthewiz/element) for server-rendered
HTML, [bytdb](https://github.com/rohanthewiz/bytdb) for storage, and a
front-end build that runs in-process — **no Node, no cgo**.

## Run

```sh
go run .
```

The server listens on `:8000` by default.

| Env var      | Default   | Purpose                                               |
|--------------|-----------|-------------------------------------------------------|
| `PORT`       | `8000`    | Listen port                                           |
| `ENV`        | `dev`     | Environment name, reported by `/api/status`           |
| `DB_PATH`    | `mini.db` | bytdb database file; one process at a time            |
| `MAX_VISITS` | `100000`  | Visits to keep; older ones are deleted. `0` keeps all |

`MAX_VISITS` also applies to visits already in the file: starting with a lower
value deletes the ones past it. A value that is not a whole number stops the
app before it opens the database.

On SIGINT or SIGTERM the server stops accepting connections and gives requests
in progress up to 8s to finish; then the store commits what is queued and
closes. If the app cannot start (port in use, say), the process exits with
code 1.

## Endpoints

- `GET /` — server-rendered landing page: records the visit, shows the running
  total (every visit ever, deleted ones included) and the five most recent.
  `HEAD /` is answered but not counted.
- `GET /api/status` — JSON `{response, env, visits}`; the client script polls
  it every 5s to keep the on-page counter live, except while the tab is hidden
- `GET /health` — liveness/readiness probe (returns `ok`)
- `GET /assets/<fingerprint>/app.css`, `.../app.js`, `.../favicon.svg` —
  front-end assets, cached for a year and never revalidated. This is the only
  way assets are served; there are no unversioned paths.

Every response carries `X-Content-Type-Options`, `Referrer-Policy` and a
`Content-Security-Policy`. The policy allows only scripts, styles, images and
requests from this origin, so inline scripts and styles, web fonts and CDNs are
blocked until `contentSecurityPolicy` in `web/server.go` allows them. HTTPS, and
the `Strict-Transport-Security` header with it, is left to whatever sits in
front of the app.

## Front-end pipeline

Sources live in `assets/` and are embedded with `go:embed`, then compiled once
per process (`sync.OnceValues`) and served from memory:

- `styles.styl` → CSS via [go-styl](https://github.com/rohanthewiz/go-styl) —
  Stylus variables, mixins, and `darken`/`lighten` all resolve at compile time
- `app.ts` → minified ES2020 via [esbuild](https://github.com/evanw/esbuild)'s
  Go API — TypeScript stripping, minification, no toolchain to install

esbuild strips types but does not *check* them, so CI runs
[tsgo](https://github.com/microsoft/typescript-go) — the Go port of the
TypeScript compiler, installed with `go install`, no Node involved:

```sh
go install github.com/microsoft/typescript-go/cmd/tsgo@latest
tsgo --noEmit -p assets
```

`main()` pre-warms both at startup, so a compile error fails the process
instead of surfacing as a 500 on the first request. Each asset is fingerprinted
at the same time — the leading 8 bytes of its compiled output's SHA-256, used
both as the `ETag` and as a path segment.

The rendered page references the fingerprinted URLs
(`/assets/1c00c0ab01df9574/app.css`), which are cached for a year with
`immutable`: that path names one exact build, so it can never return different
bytes, and a new build simply changes the path. Nothing is served at an
unversioned path.

A request for a *stale* fingerprint (a page rendered just before a deploy)
gets the current asset rather than a 404 — a 404 would break that page — but
under `no-cache` ("store it, but revalidate before reuse"), so the mismatch
corrects itself instead of being cached for a year.

## Storage

One `visits` table in bytdb, an embedded relational engine over a single
ordered keyspace. Three things shape the `store` package:

- **Writes are batched, never on the request goroutine.** `RecordVisit`
  enqueues and returns; a single writer goroutine folds up to 256 queued
  visits into one transaction, so one fsync is amortized across the batch.
  `Flush()` is a FIFO barrier for read-your-writes.
- **The count is an atomic**, seeded at `Open` from the id sequence, whose last
  value is the number of visits ever recorded. Counting by scanning was
  ~160ns/row; this is O(1) at any table size.
- **Only the newest `MAX_VISITS` are kept.** Each batch deletes the visits it
  pushes past the cap, in the same transaction, so pruning adds no fsync and
  needs no timer. bytdb reclaims the space when it compacts its log; since it
  only does so once the log has doubled since the last start, `Open` also
  compacts a log over 32MB, so frequent restarts cannot let the file grow
  without end.

`RecentVisits` is a reverse primary-key scan — the id is sequence-issued, so
"newest first" needs no index and no sort.

bytdb v0.7.0's opt-in concurrent-write (OCC) mode is deliberately **not**
used: this workload has exactly one writer, so there is no contention to
relieve, and OCC's non-transactional sequence draws would break the batch into
~9 commits instead of 1. The measurements and root cause are in the `store`
package doc.

## Performance

Measured on an Apple M3 (8 cores), full HTTP round-trips. The numbers date from
July 2026 and predate the upgrade to rweb v0.6.0, bytdb v0.27.0 and element
v0.9.0:

| Path                              | Cost                          |
|-----------------------------------|-------------------------------|
| `GET /health` (framework baseline)| ~25µs                         |
| `GET /api/status`                 | ~26µs, flat at 0–10k rows     |
| `GET /` (durable write)           | ~145µs                        |
| `GET /` under 8-way concurrency   | ~40µs/req (~25k req/s)        |
| `VisitCount()`                    | ~1.9ns, flat at any table size|
| Sustained durable visits          | ~13µs each (batched)          |

`/api/status` serves a pre-serialized body from a 1s micro-cache — every open
tab polls it, so N clients collapse into at most one marshal per second. Cache
hits are 30ns and allocation-free, against 470ns and 11 allocations for the
per-request marshal it replaced. The reported count may trail by up to a
second, which the client redraws every 5s anyway.

## Tests and benchmarks

```sh
go test ./...
go test -race ./...
go test ./... -bench . -run '^$'
tsgo --noEmit -p assets   # type-check the client script
```

CI (`.github/workflows/ci.yml`) runs on every push to `main` and every pull
request: `gofmt`, the build, `go vet`, `staticcheck`, `go test -race`,
`govulncheck`, the type check, and a Docker build whose image is started,
stopped, and restarted on the same volume.

Benchmarks turn off per-request logging (`startTestServer` sets
`Verbose: !isBench`), so `ns/op` lines are not buried in stdout. The first
iteration of the parallel benchmarks reads high — temp-dir warm-up; use
`-benchtime 3s` or discard it.

## Docker

```sh
docker build -t mini .
docker run --rm -p 8000:8000 -v mini-data:/data mini
```

Alpine-based, non-root (uid 1001), static `CGO_ENABLED=0` binary. The database
lives in `/data`; the named volume keeps it when the container is replaced. To
mount a host directory instead, make it writable by uid 1001. Add
`--build-arg BUILD_NUMBER=...` to have the build identify itself in the startup
log.
