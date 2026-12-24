# Next list

The project's one living list of follow-ups. Sessions edit it in place, so
nothing is copied forward from doc to doc, and anything that drops off shows up
as a deletion in git history. Session docs record only what they changed here.

**Next ID:** N-009

## Conventions

- **IDs** (`N-001`…) are permanent and never reused.
- **`raised`** is the filename stem of the session doc an item first appeared in.
- **Age** is computed, never stored: the number of session docs newer than the
  `raised` one.
- **`value`** is the payoff of doing the item, not the effort:
  - `high`: something is being worked around today, or a second independent
    consumer has arrived.
  - `medium`: it blocks one named thing, or it is a visible defect nobody has to
    route around yet.
  - `low`: a gap nobody has bumped into, or contingent on something that does not
    exist.
- **Sections** differ by intent and by kind of work:
  - **Open** is the next build work: code to write, a defect to fix, a decision
    to make.
  - **Validate** is the next testing: run, look, hear, measure, or write or
    repair a test. No product change is planned unless the check finds a defect,
    which is then raised as a new Open item.
  - **Roadmap** is wanted, but later.
  - **Non-goals** is likely never, kept so that it stays visibly declined.
- Nothing leaves Open, Validate or Roadmap without a line in another section.
- Open, Validate and Roadmap stay in ID order.

## Open

None.

## Validate

Items whose remaining work is purely testing: run, look, hear, measure, or write
or repair a test.

- **N-002** · raised `2026-1224-1632-upgrade-deps-lifecycle-visit-retention` · value low
  Re-measure the README performance table on a quiet machine. It dates from July
  2026 and predates the upgrades. It was also taken on an Apple M3 (8 cores), and
  the development machine is now an M5 (10 cores), so replace the whole table:
  new rows would not be comparable with old ones.
- **N-003** · raised `2026-1224-1632-upgrade-deps-lifecycle-visit-retention` · value low
  Shutdown hook error logging has no test (`runHooks` in `shutdown/service.go`).
- **N-004** · raised `2026-1224-1632-upgrade-deps-lifecycle-visit-retention` · value low
  A failed compaction at `Open` is meant to be logged and survived; no test
  covers it (`compactLargeLog` in `store/store.go`).
- **N-007** · raised `2026-1224-1645-page-polish-next-list` · value low
  Look at the page in Chrome and Firefox: the favicon shows, and the console has
  no Content-Security-Policy errors. It has only been checked in WebKit.
- **N-008** · raised `2026-1224-1645-page-polish-next-list` · value low
  The hidden-tab polling in `assets/app.ts` has no test of its behavior.
  `TestJSCompiles` only checks that the code is present; a one-off WebKit run
  showed it works. A real test needs something that runs JavaScript.

## Roadmap

Wanted, but deferred. Empty for now: no session doc defers anything. Move items
here from Open or Validate when they should wait.

## Non-goals

- **N-005** · declined `2026-0731-1306-bytdb-v0.7.0-occ-eval` — Turning on
  `bytdb.WithConcurrentWrites`. The store has a single batching writer, so there
  is no contention to relieve, and it measured 7.6× worse. The visit total also
  relies now on the gapless ids that mode gives up. Revisit only if independent
  writers ever contend, such as several unrelated tables written in parallel.
- **N-006** · declined `2026-1224-1632-upgrade-deps-lifecycle-visit-retention` —
  Expiring visits by age. The cap by number (`MAX_VISITS`) already bounds the
  file, without a timer.

## Closed

Work finished before this list was started is recorded in the session docs, not
here.

- **N-001** · raised `2026-1224-1632-upgrade-deps-lifecycle-visit-retention` · value medium · closed 2026-12-24, `2026-1224-1645-page-polish-next-list`
  Page polish:
  - set `lang` on `<html>`
  - add a favicon (`/favicon.ico` answers 404)
  - send security headers (the page has none)
  - raise the contrast of the accent color on the big numbers. It is 2.46:1,
    where text of that size needs 3:1. The session doc says 2.56:1, which was
    measured against white; the page is `#fafafa`.
  - stop polling `/api/status` from hidden tabs

  Seen while seeding this list: `lighten(paper, 2%)` in `styles.styl` compiles to
  `paper` itself, so the cards have the same background as the page.

  Done in `f87043d`: all five, and the card background as well.
