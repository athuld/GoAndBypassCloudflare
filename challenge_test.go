package goandbypasscloudflare

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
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
	if !isChallengeTitle("Access Denied | example") || isChallengeTitle("Example Domain") {
		t.Fatal("isChallengeTitle edge cases failed")
	}
	if got := activeChallengeHTML("<html><!-- window._cf_chl_opt={} --><body>" + strings.Repeat("x", 400) + "</body></html>"); strings.Contains(got, "_cf_chl_opt") {
		t.Fatal("comments should be stripped from active challenge HTML")
	}
	if mustJSON(`a"b`) != `"a\"b"` || jsString("x") != `"x"` {
		t.Fatal("JSON helper mismatch")
	}
	if u, err := parseURL("https://example.com/path"); err != nil || u.Host != "example.com" {
		t.Fatalf("parseURL = %v, %v", u, err)
	}
	if got := buildTargetURL("example.com", "//api/a", "x=1"); got != "https://example.com/api/a?x=1" {
		t.Fatalf("buildTargetURL = %q", got)
	}
}

func TestCloudflareErrorPageIsNotChallenge(t *testing.T) {
	title := "example.com | 521: Web server is down"
	html := `<html><head><title>example.com | 521: Web server is down</title></head><body><div id="cf-error-details"><h1>Web server is down</h1><p>Error code 521</p></div></body></html>`
	if isChallengeDocument(title, html) {
		t.Fatal("Cloudflare 521 origin error page must not be detected as an active challenge")
	}
	if isHardBlockDocument(title, html) {
		t.Fatal("Cloudflare 521 origin error page must not be detected as a WAF block")
	}
	st := &challengeFakeState{title: title, html: html, status: 521, url: "https://example.com/"}
	_, _, p := newChallengeFakePage(t, st)
	cfg := DefaultConfig()
	cfg.ChallengeTimeout = 5 * time.Second
	cfg.ChallengePoll = 5 * time.Millisecond
	start := time.Now()
	res := solveLoadedPage(context.Background(), p, cfg, "https://example.com/", nil, nil)
	if !res.Success || res.CFDetected || res.Status != 521 {
		t.Fatalf("521 error page result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("521 error page waited for challenge timeout: %v", elapsed)
	}

	// WAF block pages still share #cf-error-details and must keep failing fast.
	wafTitle := "Attention Required! | Cloudflare"
	wafHTML := `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1></div></body></html>`
	if !isHardBlockDocument(wafTitle, wafHTML) {
		t.Fatal("WAF block page with #cf-error-details must still be a hard block")
	}
	stWAF := &challengeFakeState{title: wafTitle, html: wafHTML, status: 403, url: "https://example.com/"}
	_, _, pWAF := newChallengeFakePage(t, stWAF)
	res = solveLoadedPage(context.Background(), pWAF, cfg, "https://example.com/", nil, nil)
	if !res.Blocked || res.Success {
		t.Fatalf("WAF block result = %+v", res)
	}
}

// challengeFakeState is a mutable browser page state used by Solve tests.
type challengeFakeState struct {
	mu               sync.Mutex
	title            string
	html             string
	status           int
	url              string
	navError         string
	titleReads       int
	clearAfterReads  int
	clearTitle       string
	clearHTML        string
	cookies          []map[string]any
	cookieAfterDelay time.Duration
	cookieSetAt      time.Time
	navFailures      int
	responseEvents   []fakeCDPEvent
}

func newChallengeFakePage(t *testing.T, st *challengeFakeState) (*Browser, *Context, *Page) {
	t.Helper()
	b, c, p, _ := newFakeCDPPage(t, func(req fakeCDPRequest) fakeCDPResult {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch req.Method {
		case "Page.navigate":
			if st.navFailures > 0 {
				st.navFailures--
				return fakeCDPResult{Result: map[string]any{"errorText": "net::ERR_CONNECTION_REFUSED"}}
			}
			if st.navError != "" {
				return fakeCDPResult{Result: map[string]any{"errorText": st.navError}}
			}
			res := fakeCDPResult{Events: []fakeCDPEvent{{Method: "Page.loadEventFired", SessionID: "sess-1"}}}
			if len(st.responseEvents) > 0 {
				res.Events = append(res.Events, st.responseEvents...)
			}
			return res
		case "Runtime.evaluate":
			params := paramsMap(req.Params)
			expr, _ := params["expression"].(string)
			switch {
			case strings.Contains(expr, "performance.getEntriesByType"):
				if strings.Contains(expr, "outerHTML") {
					return fakeCDPResult{Result: evalResponse(map[string]any{"title": st.title, "html": st.html, "status": st.status})}
				}
				return fakeCDPResult{Result: evalResponse(st.status)}
			case expr == "document.title":
				st.titleReads++
				if st.clearAfterReads > 0 && st.titleReads >= st.clearAfterReads {
					st.title = st.clearTitle
					st.html = st.clearHTML
				}
				return fakeCDPResult{Result: evalResponse(st.title)}
			case strings.Contains(expr, "outerHTML"):
				return fakeCDPResult{Result: evalResponse(st.html)}
			case expr == "location.href":
				return fakeCDPResult{Result: evalResponse(st.url)}
			case expr == "document.readyState":
				return fakeCDPResult{Result: evalResponse("complete")}
			case expr == "navigator.userAgent":
				return fakeCDPResult{Result: evalResponse("TestUA")}
			}
		case "Storage.getCookies":
			if st.cookieAfterDelay > 0 && time.Since(st.cookieSetAt) >= st.cookieAfterDelay {
				return fakeCDPResult{Result: map[string]any{"cookies": []map[string]any{{"name": "cf_clearance", "value": "token", "domain": ".example.com", "path": "/"}}}}
			}
			return fakeCDPResult{Result: map[string]any{"cookies": st.cookies}}
		case "DOM.getDocument":
			return fakeCDPResult{Result: map[string]any{"root": map[string]any{"nodeId": 1, "nodeName": "HTML"}}}
		}
		return fakeCDPResult{}
	})
	return b, c, p
}

func TestIsBypassedAndClearanceCookies(t *testing.T) {
	st := &challengeFakeState{title: "Just a moment...", html: "<html>checking</html>", url: "https://example.com/", status: 200}
	_, c, p := newChallengeFakePage(t, st)
	ctx := context.Background()
	if IsBypassed(ctx, p) {
		t.Fatal("challenge page should not be bypassed")
	}
	st.mu.Lock()
	st.title = "Example Domain"
	st.html = "<html><body>ok</body></html>"
	st.mu.Unlock()
	if !IsBypassed(ctx, p) {
		t.Fatal("normal page should be bypassed")
	}
	if hasClearanceCookie(nil, "https://example.com") || hasClearanceCookie(p, "https://example.com") {
		t.Fatal("no clearance cookie should be present")
	}
	st.mu.Lock()
	st.cookies = []map[string]any{{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/"}}
	st.mu.Unlock()
	if !hasClearanceCookie(p, "https://example.com/page") {
		t.Fatal("clearance cookie should match subdomain")
	}
	if !waitForClearanceCookie(ctx, p, "https://example.com", time.Second) {
		t.Fatal("waitForClearanceCookie should return immediately")
	}
	// Cookie arrives after a short delay.
	st.mu.Lock()
	st.cookies = nil
	st.cookieAfterDelay = 50 * time.Millisecond
	st.cookieSetAt = time.Now()
	st.mu.Unlock()
	if !waitForClearanceCookie(ctx, p, "https://example.com", time.Second) {
		t.Fatal("waitForClearanceCookie did not observe delayed cookie")
	}
	// Cancellation stops waiting.
	st.mu.Lock()
	st.cookies = nil
	st.cookieAfterDelay = 0
	st.mu.Unlock()
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if waitForClearanceCookie(cancelCtx, p, "https://example.com", time.Second) {
		t.Fatal("cancelled wait should return false")
	}
	_ = c
}

func TestSolveClearsChallengeAndHandlesTypes(t *testing.T) {
	st := &challengeFakeState{
		title: "Just a moment...", html: `<html><script>window._cf_chl_opt={}</script></html>`,
		status: 200, url: "https://example.com/", clearAfterReads: 2,
		clearTitle: "Example Domain", clearHTML: "<html><body>ready</body></html>",
		cookies: []map[string]any{{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/"}},
	}
	_, _, p := newChallengeFakePage(t, st)
	cfg := DefaultConfig()
	cfg.ChallengeTimeout = time.Second
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	logs := []string{}
	res := Solve(context.Background(), p, cfg, "https://example.com/", func(format string, args ...any) {
		logs = append(logs, format)
	})
	if !res.Success || !res.CFDetected || res.Status != 200 {
		t.Fatalf("Solve result = %+v", res)
	}
	if len(logs) == 0 {
		t.Fatal("expected challenge logs")
	}
	// FindFileURL returns the first non-HTML 200 response observed during Solve.
	st2 := &challengeFakeState{
		title: "Example Domain", html: "<html>ok</html>", status: 200, url: "https://example.com/",
		responseEvents: []fakeCDPEvent{{Method: "Page.responseReceived", SessionID: "sess-1", Params: map[string]any{
			"type": "Document",
			"response": map[string]any{
				"url": "https://cdn.example.com/file.pdf", "status": 200,
				"headers": map[string]any{"content-type": "application/pdf"}, "mimeType": "application/pdf",
			},
		}}},
	}
	_, _, p2 := newChallengeFakePage(t, st2)
	if got := FindFileURL(context.Background(), p2, cfg, "https://example.com/", nil, 200*time.Millisecond, time.Second); got != "https://cdn.example.com/file.pdf" {
		t.Fatalf("FindFileURL = %q", got)
	}
	// Idle timeout returns "" when no response arrives.
	st3 := &challengeFakeState{title: "Example Domain", html: "<html>ok</html>", status: 200, url: "https://example.com/"}
	_, _, p3 := newChallengeFakePage(t, st3)
	if got := FindFileURL(context.Background(), p3, cfg, "https://example.com/", nil, 30*time.Millisecond, time.Second); got != "" {
		t.Fatalf("FindFileURL timeout = %q", got)
	}
	// Solve failure returns "".
	st4 := &challengeFakeState{title: "Just a moment...", html: "<html>challenge</html>", status: 200, url: "https://example.com/"}
	_, _, p4 := newChallengeFakePage(t, st4)
	cfgTimeout := cfg
	cfgTimeout.ChallengeTimeout = 20 * time.Millisecond
	if got := FindFileURL(context.Background(), p4, cfgTimeout, "https://example.com/", nil, 30*time.Millisecond, 100*time.Millisecond); got != "" {
		t.Fatalf("FindFileURL failure = %q", got)
	}
}

func TestSolveLoadedPageScenarios(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ChallengeTimeout = 25 * time.Millisecond
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond

	// Already-clear page without challenge artifacts.
	st := &challengeFakeState{title: "Example Domain", html: "<html>ok</html>", status: 204, url: "https://example.com/"}
	_, _, p := newChallengeFakePage(t, st)
	res := solveLoadedPage(context.Background(), p, cfg, "https://example.com/", nil, nil)
	if !res.Success || res.CFDetected || res.Status != 204 {
		t.Fatalf("clear page result = %+v", res)
	}

	// Late clearance artifact with cf_clearance cookie is reported as CF handled.
	stArtifact := &challengeFakeState{
		title:  "Example Domain",
		html:   `<html><body><div data-src="/cdn-cgi/challenge-platform/h/b/orchestrate/chl_page/v1"></div><p>ready</p></body></html>`,
		status: 200, url: "https://example.com/",
		cookies: []map[string]any{{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/"}},
	}
	_, _, pArtifact := newChallengeFakePage(t, stArtifact)
	res = solveLoadedPage(context.Background(), pArtifact, cfg, "https://example.com/", nil, nil)
	if !res.Success || !res.CFDetected {
		t.Fatalf("artifact clearance result = %+v", res)
	}

	// Challenge never clears -> timeout.
	stTimeout := &challengeFakeState{title: "Just a moment...", html: "<html>challenge</html>", status: 200, url: "https://example.com/"}
	_, _, pTimeout := newChallengeFakePage(t, stTimeout)
	res = solveLoadedPage(context.Background(), pTimeout, cfg, "https://example.com/", nil, nil)
	if res.Success || !res.CFDetected || res.Status != 200 {
		t.Fatalf("timeout result = %+v", res)
	}

	// Initial ContentState error returns failure after retry window (context-bounded).
	var errMu sync.Mutex
	errPage, _ := newFakeCDPBrowser(t, func(req fakeCDPRequest) fakeCDPResult {
		errMu.Lock()
		defer errMu.Unlock()
		return fakeCDPResult{Error: &cdpError{Code: -1, Message: "document unavailable"}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	badPage := &Page{browser: errPage, ctx: &Context{browser: errPage, id: "c"}, sessionID: "s", targetID: "t"}
	res = solveLoadedPage(ctx, badPage, cfg, "https://example.com/", nil, nil)
	if res.Success || res.Status != 200 {
		t.Fatalf("error retry result = %+v", res)
	}

	// Clearance cookie present while challenge page remains triggers recovery navigation.
	reloaded := false
	stRecover := &challengeFakeState{
		title: "Just a moment...", html: "<html>challenge</html>", status: 200, url: "https://example.com/",
		cookies: []map[string]any{{"name": "cf_clearance", "value": "tok", "domain": ".example.com", "path": "/"}},
	}
	_, _, pRecover := newChallengeFakePage(t, stRecover)
	// Use a short timeout but the recovery threshold is 5s, so this just exercises cookie checks.
	cfgShort := cfg
	cfgShort.ChallengeTimeout = 30 * time.Millisecond
	res = solveLoadedPage(context.Background(), pRecover, cfgShort, "https://example.com/", func(context.Context) error {
		reloaded = true
		return nil
	}, nil)
	if res.Success || reloaded {
		t.Fatalf("short recovery unexpected: %+v reloaded=%v", res, reloaded)
	}
}

func TestNavigateWithRetry(t *testing.T) {
	// Success on first attempt.
	st := &challengeFakeState{title: "Example", html: "<html>ok</html>", url: "https://example.com/final"}
	_, _, p := newChallengeFakePage(t, st)
	logs := []string{}
	if !navigateWithRetry(context.Background(), p, "https://example.com", func(format string, args ...any) {
		logs = append(logs, format)
	}) {
		t.Fatal("navigateWithRetry should succeed")
	}
	// Failure on first attempt then success on retry.
	st2 := &challengeFakeState{title: "Example", html: "<html>ok</html>", url: "https://example.com/final", navFailures: 1}
	_, _, p2 := newChallengeFakePage(t, st2)
	if !navigateWithRetry(context.Background(), p2, "https://example.com", nil) {
		t.Fatal("navigateWithRetry should retry once and succeed")
	}
	// Both attempts fail.
	st3 := &challengeFakeState{url: "https://example.com", navError: "net::ERR_FAILED"}
	_, _, p3 := newChallengeFakePage(t, st3)
	if navigateWithRetry(context.Background(), p3, "https://example.com", nil) {
		t.Fatal("navigateWithRetry should fail after two attempts")
	}
	// Cancelled context stops during retry delay.
	ctx, cancel := context.WithCancel(context.Background())
	st4 := &challengeFakeState{url: "https://example.com", navError: "net::ERR_FAILED"}
	_, _, p4 := newChallengeFakePage(t, st4)
	done := make(chan bool, 1)
	go func() { done <- navigateWithRetry(ctx, p4, "https://example.com", nil) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("cancelled navigation should fail")
		}
	case <-time.After(time.Second):
		t.Fatal("navigateWithRetry did not observe cancellation")
	}
}

func TestHardBlockDetectionDoesNotCatchChallenges(t *testing.T) {
	wafHTML := `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1><p>You are unable to access supjav.com</p></div></body></html>`
	challengeHTML := `<html><head><title>Attention Required! | Cloudflare</title><script src="/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1"></script></head><body><div id="turnstile-wrapper"><input name="cf-turnstile-response"></div></body></html>`
	cases := []struct {
		name  string
		title string
		html  string
		want  bool
	}{
		{"waf block page", "Attention Required! | Cloudflare", wafHTML, true},
		{"waf error 1020", "Example", `<html><body>Error 1020: Access denied</body></html>`, true},
		{"blocked title", "Access Denied", `<html><body>no access</body></html>`, true},
		{"body marker only", "Example", `<html><body>Sorry, you have been blocked</body></html>`, true},
		{"challenge script beats blocked title", "Attention Required! | Cloudflare", challengeHTML, false},
		{"turnstile widget challenge", "Attention Required! | Cloudflare", `<html><body><form id="challenge-form"><input name="cf-turnstile-response"></form></body></html>`, false},
		{"challenge markers", "Just a moment...", `<html><body>Verify you are human. Sorry, you have been blocked</body></html>`, false},
		{"inline challenge opt", "Attention Required! | Cloudflare", `<html><body><script>window._cf_chl_opt = {}</script></body></html>`, false},
		{"inactive marker in template", "Example", `<html><body><template>Sorry, you have been blocked</template><p>content</p></body></html>`, false},
		{"normal page", "Example Domain", `<html><body>normal content</body></html>`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isHardBlockDocument(tc.title, tc.html); got != tc.want {
				t.Fatalf("isHardBlockDocument(%q, %q) = %v, want %v", tc.title, tc.html, got, tc.want)
			}
		})
	}
}

func TestHardBlockFailsFast(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ChallengeTimeout = 5 * time.Second
	cfg.ChallengePoll = 5 * time.Millisecond
	cfg.ClickCooldown = 5 * time.Millisecond
	wafHTML := `<html><head><title>Attention Required! | Cloudflare</title></head><body><div id="cf-error-details"><h1>Sorry, you have been blocked</h1><p>You are unable to access supjav.com</p></div></body></html>`
	url := "https://supjav.com/"
	st := &challengeFakeState{title: "Attention Required! | Cloudflare", html: wafHTML, status: 403, url: url}
	_, _, p := newChallengeFakePage(t, st)
	start := time.Now()
	res := solveLoadedPage(context.Background(), p, cfg, url, nil, nil)
	if !res.Blocked || res.Success || res.CFDetected || res.Status != 403 {
		t.Fatalf("hard block result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("hard block took too long: %v", elapsed)
	}

	stSolve := &challengeFakeState{title: "Attention Required! | Cloudflare", html: wafHTML, status: 403, url: url}
	_, _, pSolve := newChallengeFakePage(t, stSolve)
	start = time.Now()
	res = Solve(context.Background(), pSolve, cfg, url, nil)
	if !res.Blocked || res.Success || res.CFDetected {
		t.Fatalf("Solve hard block result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Solve hard block took too long: %v", elapsed)
	}

	// A challenge page whose blocked-looking title changes to a WAF block mid-poll
	// must still fail fast once the block page appears.
	stTransition := &challengeFakeState{
		title: "Just a moment...", html: `<html><script>window._cf_chl_opt = {}</script></html>`,
		status: 200, url: url, clearAfterReads: 1, clearTitle: "Attention Required! | Cloudflare", clearHTML: wafHTML,
	}
	_, _, pTransition := newChallengeFakePage(t, stTransition)
	start = time.Now()
	res = solveLoadedPage(context.Background(), pTransition, cfg, url, nil, nil)
	if !res.Blocked || res.Success {
		t.Fatalf("transition hard block result = %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("transition hard block took too long: %v", elapsed)
	}

	// A real challenge with an attention-required title and active challenge
	// signals must not be misclassified as a hard block.
	stChallenge := &challengeFakeState{
		title:  "Attention Required! | Cloudflare",
		html:   `<html><head><title>Attention Required! | Cloudflare</title><script src="/cdn-cgi/challenge-platform/h/g/orchestrate/chl_page/v1"></script></head><body><div id="turnstile-wrapper"><input name="cf-turnstile-response"></div></body></html>`,
		status: 200, url: url, clearAfterReads: 2, clearTitle: "Example Domain", clearHTML: "<html><body>ready</body></html>",
		cookies: []map[string]any{{"name": "cf_clearance", "value": "tok", "domain": ".supjav.com", "path": "/"}},
	}
	_, _, pChallenge := newChallengeFakePage(t, stChallenge)
	res = solveLoadedPage(context.Background(), pChallenge, cfg, url, nil, nil)
	if !res.Success || res.Blocked || !res.CFDetected {
		t.Fatalf("challenge false-positive result = %+v", res)
	}
}
