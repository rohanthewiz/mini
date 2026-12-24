# Session: page polish, living next list

- Session ID: `85439aa6-d535-4ac3-b803-b1c8eeaaeeed`
- Date: 2026-12-24
- Branch: `main`
- Continues: `2026-1224-1632-upgrade-deps-lifecycle-visit-retention.md` (same session, second part)

Seeded `ai_docs/todo/next-list.md` from the session docs, then did its only Open
item, N-001. Code shipped in `f87043d`.

## 1. The living list

Rebuilt from all 8 earlier docs. No follow-up had lapsed: each was finished in a
later doc or is a non-goal. Checking the premises against the running app
corrected two:

- The accent's contrast was 2.46:1, not the 2.56:1 in the previous doc, which was
  measured against white. The page is `#fafafa`.
- The README performance table comes from an M3; the development machine is now an
  M5. The whole table has to be replaced, not only refreshed.

It also turned up a new defect: the cards had the page's own background.

## 2. Page polish

### Security headers

`securityHeaders` in `web/server.go` is middleware, so it covers every response,
404s included (rweb routes inside the handler chain).

- **`Content-Security-Policy`** starts from `default-src 'none'` and allows this
  origin back for scripts, styles, images and `fetch`. `base-uri`, `form-action`
  and `frame-ancestors` are set too, since `default-src` does not cover them.
- **`X-Content-Type-Options: nosniff`** and **`Referrer-Policy: same-origin`**.
- **No `Strict-Transport-Security`**: the app serves plain HTTP, where browsers
  ignore it. It belongs to whatever terminates TLS.

**When extending the page:** inline scripts and styles, web fonts and CDN files
are blocked until `contentSecurityPolicy` allows them.

### Favicon

`assets/favicon.svg`, served by fingerprint like the other assets and linked from
the page, which also stops browsers asking for `/favicon.ico`. Its blue is a copy
of the stylesheet's `accent-text`; `TestFavicon` fails if the two drift apart.
Older Safari versions do not show SVG icons.

### Colors

- New token `accent-text = darken(accent, 30%)` for text. The big numbers went
  from 2.46:1 to 4.90:1. The plain accent stays on decoration.
- **Gotcha:** in Stylus and go-styl, `lighten(x, 2%)` is *relative* to the
  lightness left before white, while `lighten(x, 2)` adds 2 points. On `#fafafa`
  the first rounds to no change, which is why the cards never stood out.
- `TestTextContrast` computes the ratios from the compiled CSS, because the
  source does not show the final colors.

### Hidden tabs and language

- `refreshStatus` returns early when `document.hidden`, and a `visibilitychange`
  listener refreshes at once when the tab is shown. The timer keeps running;
  stopping and restarting it would only add state.
- `<html lang="en">`.

## Verification

- `go test -race ./...`, gofmt, vet, staticcheck, a static Linux build, and
  `tsgo --noEmit -p assets` at the version CI pins.
- Ten deliberately broken variants, each caught by a test.
- The page in real WebKit, through a small Swift `WKWebView` program (this
  machine has no Node or Chrome):

| Check | Result |
|-------|--------|
| CSP violations from the page | 0 |
| Injected inline script | blocked |
| Icon | loads as `image/svg+xml` |
| Requests while visible, 5.5s | 2 (load and one tick) |
| Requests while hidden, 11s | 0 |
| Requests right after showing | 1 |

  Visibility was simulated by overriding `document.hidden` and dispatching the
  event, not by switching tabs.

CI had not yet run on this commit when this was written.

## Next

Closed: N-001. Declined: None. Raised: N-007, N-008.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.
