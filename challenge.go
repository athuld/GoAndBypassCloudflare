package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ErrCloudflareBlocked indicates Cloudflare served an explicit WAF block page.
var ErrCloudflareBlocked = errors.New(msgCloudflareBlocked)

var blockMarkers = []string{"sorry, you have been blocked", "you have been blocked", "error 1020"}

var challengeMarkers = []string{
	"please complete the captcha",
	"enable javascript and cookies to continue",
	"checking your browser",
	"verify you are human",
}

var (
	cfChallengeTitleRe     = regexp.MustCompile(`(?i)^(?:just a moment|please wait|checking your browser(?: before accessing .*)?|attention required|verify you are human)[.!…]*(?:\s*[|-]\s*cloudflare)?$`)
	cfInactiveHTMLRe       = regexp.MustCompile(`(?is)<(?:template|noscript|textarea|style)\b[^>]*>.*?</(?:template|noscript|textarea|style)>|<!--.*?-->`)
	cfScriptRe             = regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`)
	cfScriptSrcRe          = regexp.MustCompile(`(?i)\bsrc\s*=\s*["'][^"']*orchestrate/chl_page[^"']*["']`)
	cfChlOptAssignRe       = regexp.MustCompile(`(?i)(?:^|[;{}\s])(?:window\.)?_cf_chl_opt\s*=\s*\{`)
	cfActiveIDRe           = regexp.MustCompile(`(?i)\bid\s*=\s*["'](?:challenge-running|cf-challenge-running|turnstile-wrapper|challenge-form|cf-error-details)["']`)
	cfSolvableIDRe         = regexp.MustCompile(`(?i)\bid\s*=\s*["'](?:challenge-running|cf-challenge-running|turnstile-wrapper|challenge-form)["']|cf-turnstile-response|cf-chl-widget|challenges\.cloudflare\.com/turnstile`)
	cfAnyMarkerRe          = regexp.MustCompile(`(?i)_cf_chl_opt|orchestrate/chl_page|just a moment|please wait|checking your browser|attention required|verify you are human|(?:cf-)?challenge-running|turnstile-wrapper|challenge-form|cf-error-details|__CF\$cv\$params|/cdn-cgi/challenge-platform/`)
	cfScriptBodyRe         = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	cfChallengePlatformRe  = regexp.MustCompile(`(?i)/cdn-cgi/challenge-platform/[^"']*orchestrate/chl_page`)
	cfPassiveChallengeJSRe = regexp.MustCompile(`(?i)\bsrc\s*=\s*["'][^"']*/cdn-cgi/challenge-platform/[^"']*jsd/main\.js[^"']*["']`)
)

func activeChallengeHTML(html string) string {
	return cfInactiveHTMLRe.ReplaceAllString(html, "")
}

func hasCloudflareChallengeScript(html string) bool {
	for _, script := range cfScriptRe.FindAllString(html, -1) {
		attrs := script
		if end := strings.IndexByte(attrs, '>'); end >= 0 {
			attrs = attrs[:end+1]
		}
		if cfScriptSrcRe.MatchString(attrs) {
			return true
		}
		if m := cfScriptBodyRe.FindStringSubmatch(script); len(m) == 2 && cfChlOptAssignRe.MatchString(m[1]) {
			return true
		}
	}
	return false
}

func isChallengeTitle(title string) bool {
	if cfChallengeTitleRe.MatchString(strings.TrimSpace(title)) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(title)), "access denied")
}

func isHardBlockTitle(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	return strings.HasPrefix(lower, "access denied") || strings.HasPrefix(lower, "attention required")
}

func hasActiveChallengeSignals(html string) bool {
	body := activeChallengeHTML(html)
	if hasCloudflareChallengeScript(body) || cfChlOptAssignRe.MatchString(body) {
		return true
	}
	if cfSolvableIDRe.MatchString(body) || cfChallengePlatformRe.MatchString(body) {
		return true
	}
	lowered := strings.ToLower(body)
	for _, marker := range challengeMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	if len(body) < 3000 && (strings.Contains(body, "__CF$cv$params") || cfPassiveChallengeJSRe.MatchString(body)) {
		return true
	}
	return false
}

// isHardBlockDocument detects explicit Cloudflare WAF blocks but leaves
// solvable challenge pages to the challenge solver.
func isHardBlockDocument(title, html string) bool {
	body := activeChallengeHTML(html)
	if hasActiveChallengeSignals(body) {
		return false
	}
	lowered := strings.ToLower(body)
	for _, marker := range blockMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return isHardBlockTitle(title)
}

func isHardBlockResponse(contentType string, body []byte) bool {
	if len(body) == 0 {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if ct != "" && !strings.Contains(ct, "html") && !strings.HasPrefix(ct, "text/") {
		return false
	}
	html := string(body)
	return isHardBlockDocument(extractHTMLTitle(html), html)
}

func isChallengeDocument(title, html string) bool {
	if isChallengeTitle(title) {
		return true
	}
	body := activeChallengeHTML(html)
	lowered := strings.ToLower(body)
	for _, marker := range blockMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	for _, marker := range challengeMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	if !cfAnyMarkerRe.MatchString(body) {
		return false
	}
	if hasCloudflareChallengeScript(body) || cfActiveIDRe.MatchString(body) {
		return true
	}
	// Passive bot-management telemetry includes __CF$cv$params and challenge
	// platform scripts on fully rendered pages. Only treat them as a challenge
	// on a near-empty page (a lean challenge stub).
	if len(body) < 3000 {
		if strings.Contains(body, "__CF$cv$params") || cfPassiveChallengeJSRe.MatchString(body) {
			return true
		}
	}
	return false
}

// ChallengeResult captures the outcome of navigating through a Cloudflare interstitial.
type ChallengeResult struct {
	Success    bool
	CFDetected bool
	Status     int
	Blocked    bool
}

// IsBypassed checks whether the current document is past the challenge and not a block page.
func IsBypassed(ctx context.Context, p *Page) bool {
	title, html, _, err := p.ContentState(ctx)
	if err != nil {
		return false
	}
	return !isChallengeDocument(title, html)
}

func hasClearanceCookie(p *Page, rawURL string) bool {
	if p == nil || p.ctx == nil {
		return false
	}
	cookies, err := p.ctx.GetCookiesForURL(rawURL)
	return err == nil && cookies["cf_clearance"] != ""
}

func waitForClearanceCookie(ctx context.Context, p *Page, rawURL string, max time.Duration) bool {
	if hasClearanceCookie(p, rawURL) {
		return true
	}
	if max <= 0 {
		max = 5 * time.Second
	}
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(150 * time.Millisecond):
		}
		if hasClearanceCookie(p, rawURL) {
			return true
		}
	}
	return false
}

func challengeArtifacts(html string) bool {
	body := activeChallengeHTML(html)
	return hasCloudflareChallengeScript(body) || cfChallengePlatformRe.MatchString(body)
}

func navigateWithRetry(ctx context.Context, p *Page, rawURL string, logf func(string, ...any)) bool {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt == 1 {
			logf("Navigating to %s", sanitizeURLForLog(rawURL))
		} else {
			logf("Retrying navigation to %s", sanitizeURLForLog(rawURL))
		}
		if err := p.Navigate(ctx, rawURL, 30*time.Second); err != nil {
			logf("Navigation failed: %s", safeErrorForLog(err))
		} else {
			deadline := time.Now().Add(5 * time.Second)
			blank := false
			for {
				pageURL, _ := p.URL(ctx)
				if strings.HasPrefix(pageURL, "chrome-error://") {
					logf("Navigation failed (proxy or network error) for %s", sanitizeURLForLog(rawURL))
					break
				}
				if pageURL != "" && pageURL != "about:blank" {
					return true
				}
				if time.Now().After(deadline) {
					logf("Navigation failed (proxy or network error) for %s", sanitizeURLForLog(rawURL))
					blank = true
					break
				}
				select {
				case <-ctx.Done():
					return false
				case <-time.After(50 * time.Millisecond):
				}
			}
			if !blank {
				continue
			}
		}
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	return false
}

// Solve navigates to rawURL and handles Cloudflare challenge pages until they clear or time out.
func Solve(ctx context.Context, p *Page, cfg Config, rawURL string, logf func(string, ...any)) ChallengeResult {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if !navigateWithRetry(ctx, p, rawURL, logf) {
		return ChallengeResult{Success: false, CFDetected: false, Status: 0}
	}
	return solveLoadedPage(ctx, p, cfg, rawURL, nil, logf)
}

// solveLoadedPage resolves a challenge on the currently loaded page. reload is used
// when a stale clearance requires one fresh navigation; nil falls back to a GET.
func solveLoadedPage(ctx context.Context, p *Page, cfg Config, rawURL string, reload func(context.Context) error, logf func(string, ...any)) ChallengeResult {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfDetected := false
	status := 0
	title, html, navStatus, err := p.ContentState(ctx)
	if navStatus != 0 {
		status = navStatus
	}
	if err != nil {
		// The document can be briefly unreadable while a JS redirect or
		// challenge commit is in progress. Poll briefly before giving up.
		retryUntil := time.Now().Add(2 * time.Second)
		for err != nil && time.Now().Before(retryUntil) && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
			title, html, navStatus, err = p.ContentState(ctx)
			if navStatus != 0 {
				status = navStatus
			}
		}
	}
	if status == 0 {
		status = 200
	}
	if err != nil {
		logf("Could not read page content: %s", safeErrorForLog(err))
		return ChallengeResult{Success: false, CFDetected: cfDetected, Status: status}
	}
	if isHardBlockDocument(title, html) {
		logf("Cloudflare hard block detected for %s", sanitizeURLForLog(rawURL))
		return ChallengeResult{Success: false, CFDetected: false, Status: status, Blocked: true}
	}
	if !isChallengeDocument(title, html) {
		if challengeArtifacts(html) {
			grace := 5 * time.Second
			if cfg.ChallengeTimeout > 0 && cfg.ChallengeTimeout < grace {
				grace = cfg.ChallengeTimeout
			}
			if waitForClearanceCookie(ctx, p, rawURL, grace) {
				st := p.NavigationStatus(ctx)
				if st == 0 {
					st = status
				}
				logf("Cloudflare clearance detected")
				return ChallengeResult{Success: true, CFDetected: true, Status: st}
			}
		}
		logf("No Cloudflare challenge detected for %s", sanitizeURLForLog(rawURL))
		return ChallengeResult{Success: true, CFDetected: false, Status: status}
	}
	cfDetected = true
	logf("Cloudflare challenge detected; polling for clearance")
	deadline := time.Now().Add(cfg.ChallengeTimeout)
	poll := cfg.ChallengePoll
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	var nextClick, clearanceAt, nextClearanceCheck time.Time
	recovered := false
	grace := 5 * time.Second
	if cfg.ChallengeTimeout > 0 && cfg.ChallengeTimeout < grace {
		grace = cfg.ChallengeTimeout
	}
	for {
		// While the challenge title is active, skip serializing the full DOM on
		// every poll. The markup check only matters once the title changes or is
		// absent (for example a challenge without a Cloudflare title).
		title, titleErr := p.Title(ctx)
		if titleErr == nil && (!isChallengeTitle(title) || isHardBlockTitle(title)) {
			fullTitle, html, navStatus, err := p.ContentState(ctx)
			if err == nil {
				if navStatus != 0 {
					status = navStatus
				}
				if isHardBlockDocument(fullTitle, html) {
					logf("Cloudflare hard block detected for %s", sanitizeURLForLog(rawURL))
					return ChallengeResult{Success: false, CFDetected: false, Status: status, Blocked: true}
				}
				if !isChallengeDocument(fullTitle, html) {
					waitForClearanceCookie(ctx, p, rawURL, grace)
					st := navStatus
					if st == 0 {
						st = status
					}
					logf("Cloudflare challenge cleared")
					return ChallengeResult{Success: true, CFDetected: true, Status: st}
				}
			}
		}
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
		if !now.Before(nextClearanceCheck) {
			nextClearanceCheck = now.Add(500 * time.Millisecond)
			if hasClearanceCookie(p, rawURL) {
				if clearanceAt.IsZero() {
					clearanceAt = now
				}
				if !recovered && now.Sub(clearanceAt) >= 5*time.Second {
					recovered = true
					logf("Cloudflare clearance present but challenge remains; retrying navigation")
					var navErr error
					if reload != nil {
						navErr = reload(ctx)
					} else {
						navErr = p.Navigate(ctx, rawURL, 30*time.Second)
					}
					if navErr != nil {
						logf("Recovery navigation failed for %s: %s", sanitizeURLForLog(rawURL), safeErrorForLog(navErr))
					}
					nextClick = time.Time{}
					clearanceAt = now
					nextClearanceCheck = time.Time{}
					if nd := now.Add(5 * time.Second); deadline.Before(nd) {
						deadline = nd
					}
					continue
				}
			} else {
				clearanceAt = time.Time{}
			}
		}
		if !now.Before(nextClick) && p.ClickTurnstile(ctx) {
			logf("Turnstile checkbox clicked")
			nextClick = now.Add(cfg.ClickCooldown)
		}
		select {
		case <-ctx.Done():
			return ChallengeResult{Success: false, CFDetected: cfDetected, Status: status}
		case <-time.After(poll):
		}
	}
	logf("Failed to solve Cloudflare challenge for %s", sanitizeURLForLog(rawURL))
	return ChallengeResult{Success: false, CFDetected: cfDetected, Status: status}
}

// FindFileURL navigates to a JS-gated page and returns the URL of the first non-HTML 200 document
// it redirects to, or "" when no such document appears before the idle/total limits.
func FindFileURL(ctx context.Context, p *Page, cfg Config, rawURL string, logf func(string, ...any), idle, total time.Duration) string {
	if idle <= 0 {
		idle = 6 * time.Second
	}
	if total <= 0 {
		total = 25 * time.Second
	}
	events, cancel := p.browser.conn.subscribe(p.sessionID, "Page.responseReceived")
	defer cancel()
	done := make(chan string, 1)
	stop := make(chan struct{})
	go func() {
		deadline := time.Now().Add(total)
		timer := time.NewTimer(idle)
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-timer.C:
				select {
				case done <- "":
				default:
				}
				return
			case raw := <-events.ch:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idle)
				if time.Now().After(deadline) {
					done <- ""
					return
				}
				var ev struct {
					Type     string `json:"type"`
					Response struct {
						URL     string            `json:"url"`
						Status  int               `json:"status"`
						Headers map[string]string `json:"headers"`
						Mime    string            `json:"mimeType"`
					} `json:"response"`
				}
				if json.Unmarshal(raw, &ev) != nil || ev.Type != "Document" {
					continue
				}
				ct := ""
				for k, v := range ev.Response.Headers {
					if strings.EqualFold(k, "content-type") {
						ct = v
						break
					}
				}
				if ct == "" {
					ct = ev.Response.Mime
				}
				ct = strings.ToLower(ct)
				if ev.Response.Status == 200 && ct != "" && !strings.Contains(ct, "text/html") {
					done <- ev.Response.URL
					return
				}
			}
		}
	}()
	res := Solve(ctx, p, cfg, rawURL, logf)
	if !res.Success {
		close(stop)
		return ""
	}
	select {
	case u := <-done:
		close(stop)
		return u
	case <-ctx.Done():
		close(stop)
		return ""
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// JSEscaped string literal for embedding into scripts.
func jsString(s string) string { return mustJSON(s) }

func parseURL(raw string) (*url.URL, error) {
	return url.Parse(raw)
}

func buildTargetURL(hostname, path, rawQuery string) string {
	raw := hostname
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	base := u.Scheme + "://" + u.Host
	safePath := "/" + strings.TrimLeft(path, "/")
	target := base + safePath
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	return target
}
