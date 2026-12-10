package markup

import "testing"

// Agent prose is untrusted, and a model-written link that browsers read as another host is a way off the site under this site's own styling.
func TestProseLinksNeverLeaveTheSiteByAPathSpelling(t *testing.T) {
	t.Parallel()

	for destination, want := range map[string]string{
		"/p/demo/runs/1":    "/p/demo/runs/1",
		"#top":              "#top",
		"//evil.example":    "",
		"/\\evil.example":   "",
		"/\t/evil.example":  "",
		"/\n/evil.example":  "",
		"https://ok.test/a": "https://ok.test/a",
	} {
		if got := SafeURL(destination); got != want {
			t.Errorf("SafeURL(%q) = %q, want %q", destination, got, want)
		}
	}
}
