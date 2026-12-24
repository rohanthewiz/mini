package assets

import (
	"encoding/xml"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestCSSCompiles guards the embedded Stylus source: a syntax error in
// styles.styl fails here at test time instead of at server startup.
func TestCSSCompiles(t *testing.T) {
	css, err := CSS()
	if err != nil {
		t.Fatalf("CSS(): %v", err)
	}
	if !strings.Contains(css.Body, "body") {
		t.Fatalf("compiled CSS missing body rule:\n%s", css.Body)
	}
	// Stylus variables must be resolved away, never emitted literally.
	if strings.Contains(css.Body, "accent") {
		t.Fatalf("compiled CSS leaked a Stylus variable name:\n%s", css.Body)
	}
}

// TestJSCompiles guards the embedded TypeScript source the same way.
func TestJSCompiles(t *testing.T) {
	js, err := JS()
	if err != nil {
		t.Fatalf("JS(): %v", err)
	}
	if strings.Contains(js.Body, "interface ") {
		t.Fatalf("esbuild left TypeScript syntax in output:\n%s", js.Body)
	}
	// A hidden tab must not poll, and must catch up when shown again. Running
	// the script would take a browser; this only guards against losing either.
	for _, want := range []string{"document.hidden", "visibilitychange"} {
		if !strings.Contains(js.Body, want) {
			t.Fatalf("minified JS lost its %s handling:\n%s", want, js.Body)
		}
	}
	// Minification sanity: output should be substantially smaller than source.
	if len(js.Body) >= len(typeScriptSrc) {
		t.Fatalf("minified JS (%d bytes) is not smaller than source (%d bytes)",
			len(js.Body), len(typeScriptSrc))
	}
}

// TestETagsAreStableAndDistinct pins the two properties the cache headers
// depend on: the tag for a given build never moves (a client's stored copy
// stays valid), and the two assets never share a tag (a stale CSS can never
// validate against the JS).
func TestETagsAreStableAndDistinct(t *testing.T) {
	css, err := CSS()
	if err != nil {
		t.Fatalf("CSS(): %v", err)
	}
	js, err := JS()
	if err != nil {
		t.Fatalf("JS(): %v", err)
	}

	if css.ETag == "" || js.ETag == "" {
		t.Fatalf("empty ETag: css=%q js=%q", css.ETag, js.ETag)
	}
	// RFC 9110 requires the tag be quoted on the wire.
	if !strings.HasPrefix(css.ETag, `"`) || !strings.HasSuffix(css.ETag, `"`) {
		t.Fatalf("css ETag %q is not quoted", css.ETag)
	}
	if css.ETag == js.ETag {
		t.Fatalf("css and js share an ETag: %q", css.ETag)
	}

	again, err := CSS()
	if err != nil {
		t.Fatalf("CSS() again: %v", err)
	}
	if again.ETag != css.ETag {
		t.Fatalf("ETag changed between calls: %q -> %q", css.ETag, again.ETag)
	}
}

// TestFingerprintedURLs pins the URL shape the web layer routes on and the
// relationship between the two forms of the hash — the ETag is the
// fingerprint quoted, so a URL match and a header match always agree.
func TestFingerprintedURLs(t *testing.T) {
	css, err := CSS()
	if err != nil {
		t.Fatalf("CSS(): %v", err)
	}
	js, err := JS()
	if err != nil {
		t.Fatalf("JS(): %v", err)
	}

	if css.URL != "/assets/"+css.Fingerprint+"/app.css" {
		t.Fatalf("css URL = %q, does not embed fingerprint %q", css.URL, css.Fingerprint)
	}
	if js.URL != "/assets/"+js.Fingerprint+"/app.js" {
		t.Fatalf("js URL = %q, does not embed fingerprint %q", js.URL, js.Fingerprint)
	}
	if css.ETag != `"`+css.Fingerprint+`"` {
		t.Fatalf("ETag %q is not the quoted fingerprint %q", css.ETag, css.Fingerprint)
	}
	// 8 bytes of SHA-256, hex-encoded.
	if len(css.Fingerprint) != 16 {
		t.Fatalf("fingerprint %q is %d chars, want 16", css.Fingerprint, len(css.Fingerprint))
	}
}

// cssColor returns the value of a color property in the compiled stylesheet's
// rule for selector.
func cssColor(t *testing.T, css, selector, property string) string {
	t.Helper()

	rule := regexp.MustCompile(`(?:^|\})` + regexp.QuoteMeta(selector) + `\{([^}]*)\}`).FindStringSubmatch(css)
	if rule == nil {
		t.Fatalf("no rule for %s in:\n%s", selector, css)
	}
	value := regexp.MustCompile(`(?:^|;)` + property + `:(#[0-9a-f]+)`).FindStringSubmatch(rule[1])
	if value == nil {
		t.Fatalf("no hex %s in the rule for %s: %s", property, selector, rule[1])
	}
	return value[1]
}

// luminance is the WCAG relative luminance of a #rgb or #rrggbb color.
func luminance(t *testing.T, hex string) float64 {
	t.Helper()

	digits := strings.TrimPrefix(hex, "#")
	if len(digits) == 3 {
		digits = string([]byte{digits[0], digits[0], digits[1], digits[1], digits[2], digits[2]})
	}
	rgb, err := strconv.ParseUint(digits, 16, 32)
	if err != nil || len(digits) != 6 {
		t.Fatalf("not a hex color: %q", hex)
	}

	channel := func(shift uint) float64 {
		c := float64(rgb>>shift&0xff) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(16) + 0.7152*channel(8) + 0.0722*channel(0)
}

// TestTextContrast checks the colors that come out of the stylesheet, which the
// source does not show: they are computed from the tokens at compile time. All
// text has to reach 4.5:1, the WCAG AA minimum for normal sizes.
func TestTextContrast(t *testing.T) {
	const minContrast = 4.5

	css, err := CSS()
	if err != nil {
		t.Fatalf("CSS(): %v", err)
	}
	page := cssColor(t, css.Body, "body", "background")
	card := cssColor(t, css.Body, ".stats", "background")
	if card == page {
		t.Errorf("cards have the page's own background, %s", card)
	}

	for _, tc := range []struct{ selector, background string }{
		{"body", page},
		{"h1", page},
		{".stats .stat .num", card},
		{".stats .stat .label", card},
	} {
		text := cssColor(t, css.Body, tc.selector, "color")
		lighter, darker := luminance(t, tc.background), luminance(t, text)
		if ratio := (lighter + 0.05) / (darker + 0.05); ratio < minContrast {
			t.Errorf("%s: %s on %s is %.2f:1, want at least %v:1",
				tc.selector, text, tc.background, ratio, minContrast)
		}
	}
}

// TestFavicon: the icon is served as written, so a typo in it would only show
// up as a missing icon in the browser. Its color is a copy of the stylesheet's.
func TestFavicon(t *testing.T) {
	icon := Favicon()

	var root struct{ XMLName xml.Name }
	if err := xml.Unmarshal([]byte(icon.Body), &root); err != nil {
		t.Fatalf("favicon is not well-formed XML: %v", err)
	}
	// Browsers ignore an SVG image that does not declare its namespace.
	if root.XMLName.Local != "svg" || root.XMLName.Space != "http://www.w3.org/2000/svg" {
		t.Fatalf("favicon root element = %v", root.XMLName)
	}

	css, err := CSS()
	if err != nil {
		t.Fatalf("CSS(): %v", err)
	}
	if accent := cssColor(t, css.Body, "h1", "color"); !strings.Contains(icon.Body, accent) {
		t.Fatalf("favicon does not use the stylesheet's accent-text, %s", accent)
	}
	if icon.URL != "/assets/"+icon.Fingerprint+"/favicon.svg" {
		t.Fatalf("favicon URL = %q", icon.URL)
	}
}
