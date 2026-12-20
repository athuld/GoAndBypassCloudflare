package goandbypasscloudflare

import (
	"strings"
	"testing"
)

func TestChallengeDocumentDetection(t *testing.T) {
	if isChallengeDocument("Worldwide Overview | Cloudflare Radar", "<html><body>Cloudflare Radar status: operational. Turnstile widget docs.</body></html>") {
		t.Fatal("normal page containing the Cloudflare brand must not be treated as a challenge")
	}
	if hasChallengeArtifacts := challengeArtifacts("<html><script src=\"/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1\"></script></html>"); !hasChallengeArtifacts {
		t.Fatal("challenge platform script should be treated as a late clearance artifact")
	}
	cases := []struct {
		title string
		html  string
		want  bool
	}{
		{"Just a moment...", "<html><body>checking</body></html>", true},
		{"", "<html><script>window._cf_chl_opt = {}</script></html>", true},
		{"Attention Required! | Cloudflare", "<html>access denied</html>", true},
		{"Blocked", "<html>Sorry, you have been blocked</html>", true},
		{"Login", "<html><body>Please complete the captcha to continue</body></html>", true},
		{"Example Domain", "<html><body>Example content</body></html>", false},
		{"nowsecure.nl", "<html><div id=\"cf-chl-widget-demo\"><input name=\"cf-turnstile-response\"></div></html>", false},
		{"Article", "<html><body>" + strings.Repeat("content ", 500) + "<script>window.__CF$cv$params={r:'x'}</script></body></html>", false},
		{"Article", "<html><body>" + strings.Repeat("content ", 500) + "cf_chl_opt docs</body></html>", false},
		{"Article", "<html><template><script>window._cf_chl_opt = {}</script></template><body>" + strings.Repeat("content ", 500) + "</body></html>", false},
		{"Stub", "<html><head><script src=\"/cdn-cgi/challenge-platform/h/b/jsd/main.js\"></script></head><body></body></html>", true},
	}
	for _, tc := range cases {
		if got := isChallengeDocument(tc.title, tc.html); got != tc.want {
			t.Errorf("isChallengeDocument(%q, %q) = %v, want %v", tc.title, tc.html, got, tc.want)
		}
	}
}
