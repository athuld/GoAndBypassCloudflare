package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

var blockMarkers = []string{"you have been blocked", "sorry, you have been blocked", "error 1020", "access denied"}

var challengeMarkers = []string{
	"just a moment",
	"please complete the captcha",
	"checking your browser",
	"enable javascript and cookies to continue",
	"_cf_chl_opt",
	"cf_chl_",
}

func isChallengeDocument(title, html string) bool {
	if strings.Contains(strings.ToLower(title), "just a moment") {
		return true
	}
	lowered := strings.ToLower(html)
	for _, marker := range challengeMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	for _, marker := range blockMarkers {
		if strings.Contains(lowered, marker) {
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
}

// IsBypassed checks whether the current document is past the challenge and not a block page.
func IsBypassed(ctx context.Context, p *Page) bool {
	title, err := p.Title(ctx)
	if err != nil {
		return false
	}
	lowerTitle := strings.ToLower(title)
	if strings.Contains(lowerTitle, "just a moment") || strings.Contains(lowerTitle, "attention required") {
		return false
	}
	html, err := p.HTML(ctx)
	if err != nil {
		return false
	}
	lowered := strings.ToLower(html)
	if strings.Contains(lowered, "please complete the captcha") ||
		strings.Contains(lowered, "enable javascript and cookies to continue") ||
		strings.Contains(lowered, "_cf_chl_opt") || strings.Contains(lowered, "cf_chl_") {
		return false
	}
	for _, marker := range blockMarkers {
		if strings.Contains(lowered, marker) {
			return false
		}
	}
	return true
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
	lowered := strings.ToLower(html)
	return strings.Contains(lowered, "/cdn-cgi/challenge-platform") || strings.Contains(lowered, "_cf_chl_opt") || strings.Contains(lowered, "cf_chl_")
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
	status := p.NavigationStatus(ctx)
	if status == 0 {
		status = 200
	}
	title, _ := p.Title(ctx)
	html, err := p.HTML(ctx)
	if err != nil {
		logf("Could not read page content: %s", safeErrorForLog(err))
		return ChallengeResult{Success: IsBypassed(ctx, p), CFDetected: cfDetected, Status: status}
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
		poll = 250 * time.Millisecond
	}
	var nextClick, clearanceAt time.Time
	recovered := false
	grace := 5 * time.Second
	if cfg.ChallengeTimeout > 0 && cfg.ChallengeTimeout < grace {
		grace = cfg.ChallengeTimeout
	}
	for {
		if IsBypassed(ctx, p) {
			waitForClearanceCookie(ctx, p, rawURL, grace)
			st := p.NavigationStatus(ctx)
			if st == 0 {
				st = status
			}
			logf("Cloudflare challenge cleared")
			return ChallengeResult{Success: true, CFDetected: true, Status: st}
		}
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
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
				if nd := now.Add(5 * time.Second); deadline.Before(nd) {
					deadline = nd
				}
				continue
			}
		} else {
			clearanceAt = time.Time{}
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
