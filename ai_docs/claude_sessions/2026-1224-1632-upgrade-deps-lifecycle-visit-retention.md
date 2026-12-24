# Session: dependency upgrade, startup/shutdown fixes, visit retention

- Session ID: `85439aa6-d535-4ac3-b803-b1c8eeaaeeed`
- Date: 2026-12-24
- Branch: `main` (work done on `upgrade-deps-and-fix-lifecycle` and `visit-retention`)
- Continues: `2026-0731-1751-ci-bump-retire-bare-routes-badge.md`

Started as a review of the app ("what can be updated or improved"), then did the
work in two parts:

| Part | Commits | How it landed |
|------|---------|---------------|
| 1. Upgrades, bug fixes, CI, Docker | `22860b9`, `92736ed`, `78263a8` | PR #1, merged as `b769c98` |
| 2. Visit retention, startup count | `bc0fc10` | fast-forwarded to `main`, no PR |

## Part 1: upgrades and fixes

### Versions

Go 1.26.1 → 1.26.12 (clears three reachable standard library vulnerabilities),
rweb 0.1.26 → 0.6.0, bytdb 0.7.0 → 0.27.0, btypedb 0.7.0 → 0.12.0,
element 0.5.6 → 0.9.0, esbuild 0.28.1 → 0.28.2, Alpine 3.20 → 3.25.

Existing database files open unchanged. bytdb now locks the file, so a second
process on the same one fails to start.

### Bugs fixed (each reproduced on the old code first)

- **Port in use:** the process logged the error and stayed up, serving nothing.
  It now exits with code 1.
- **SIGTERM dropped requests in progress.** The server now drains (up to 8s,
  under `docker stop`'s 10s) before the store closes.
- **`Flush` could block forever** when it raced `Close`: its barrier landed
  behind the stop message, with no writer left to release it.
- **`RecentVisits(0)`** returned one row.
- **Visit paths** were written into the page unescaped (`T` → `TE`).
- **`HEAD /`** is not counted as a visit. rweb 0.6.0 answers it from the GET route.

### Decisions

- `web.StartWebServer` became `web.NewServer` with `Run` and `Shutdown`. rweb's
  own `Run` handles SIGTERM too, and with two listeners neither could make the
  store wait for the server. Now only the `shutdown` package handles signals.
- Shutdown hooks run one at a time, last registered first, instead of
  concurrently.
- The Docker database lives in `/data`, a volume. A container that never set
  `DB_PATH` kept it at `/app/mini.db`; copy it over to keep its visits.
- CI gained gofmt, staticcheck, govulncheck (its own job, since it can fail with
  no code change), and a Docker job that replaces the container and checks that
  the visit is still there.

## Part 2: visit retention

`MAX_VISITS` (default 100,000; `0` keeps all) caps the visits kept.

**Before deploying over an existing database:** the first start permanently
deletes everything past the cap, and logs how many. Set `MAX_VISITS` first if
that is not wanted.

### Design

- **Cap by number, not age.** It bounds the table whatever the traffic and needs
  no timer. Ids are in order, so what goes is a range at the low end of the
  primary key: no index needed.
- **Pruning rides in the batch transaction**, so it adds no fsync and a crash
  cannot leave one done without the other. `Open` handles a backlog in chunks of
  10,000.
- **The running total comes from the id sequence** (`PeekSeq` − 1), not from
  rows. It still covers pruned visits, and it is one key read. This replaced the
  planned `Engine.Count`, which would have made the total fall after pruning.
  It relies on the sequence having no gaps, which holds only in bytdb's default
  write mode; `TestRolledBackBatchLeavesNoGap` pins it.
- **`store.Open` takes the cap as a required argument**, because it decides
  whether data is deleted. `store.KeepAll` turns it off.
- **An unparsable `MAX_VISITS` stops the app** before the database is opened. A
  typo in a higher cap must not prune down to the default.

### Finding: deleting rows does not bound the file

The engine compacts only once the log has doubled *since it was opened*, and
each open takes the current size as the new baseline. An app that restarts often
never gets there. With 100k visits kept and 90k arriving between restarts:

```
MB after each restart, pruning only:     11 25 40 54 69 83 ... 185 199 214
MB after each restart, compact at Open:  11 25 39 22 36 22 ... 36 22
```

So `Open` compacts a log over 32MB when a cap is set. That took ~15ms for 100k
visits, whatever the size of the log.

### Measurements

| What | Result |
|------|--------|
| Opening a 1M-visit file | 116ms for the engine, 64ms for the old counting scan |
| `Engine.Count`, 1M rows | 7ms |
| `PeekSeq` | ~3µs |
| Pruning a backlog | ~0.66µs per row |
| Sustained durable visit | ~15.7µs, the same with and without the cap |

The counting scan was the smaller part of startup. Keeping the log small matters
more, because the engine replays all of it on open.

## Verification

- `go test -race ./...`, gofmt, vet, staticcheck, govulncheck and a static Linux
  build all pass. The new store and main tests also passed on repeat runs under
  the race detector.
- Each fix or behavior was broken on purpose in a scratch copy, 8 in part 1 and
  10 in part 2. A test caught every one.
- A database written by the original code (`7af06dc`) opened with the right total
  and was trimmed correctly.
- CI passed on PR #1 and on its merge to `main`. It had not yet run on part 2
  when this was written.

## Working notes

- `TestMain` in `main_test.go` re-executes the test binary as the app when
  `MINI_TEST_RUN_MAIN` is set. That is how exit codes, signals and environment
  variables are tested.
- zsh rejects a glob that matches nothing, before the command runs:
  `rm -f *` in an empty directory, or an unquoted `grep --include=*_test.go`.
  Quote the pattern.
- Benchmarks taken while other heavy jobs ran were useless (load average near
  50). Check `uptime` first.

## Next

- Page polish: set `lang` on `<html>`, add a favicon and security headers, raise
  the accent color's contrast (2.56:1 now), and stop polling `/api/status` from
  hidden tabs.
- Revisit `bytdb.WithConcurrentWrites` only if independent writers ever contend.
  **Non-goal** for the current single-writer design: it measured 7.6× worse (see
  `2026-0731-1306-bytdb-v0.7.0-occ-eval.md`), and the visit total now relies on
  the gapless ids that mode gives up.
- Expiring visits by age. **Non-goal**: the cap by number already bounds the
  file, without a timer.

**Validate**

- Re-measure the README performance table on a quiet machine. It dates from July
  2026 and predates the upgrades.
- Shutdown hook error logging has no test.
- A failed compaction at `Open` is meant to be logged and survived; no test
  covers it.
