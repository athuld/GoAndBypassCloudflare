package goandbypasscloudflare

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

var blockMarkers = []string{"you have been blocked", "sorry, you have been blocked", "error 1020", "access denied"}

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
	if strings.Contains(strings.ToLower(title), "just a moment") {
		return false
	}
	html, err := p.HTML(ctx)
	if err != nil {
		return false
	}
	lowered := strings.ToLower(html)
	if strings.Contains(lowered, "please complete the captcha") {
		return false
	}
	for _, marker := range blockMarkers {
		if strings.Contains(lowered, marker) {
			return false
		}
	}
	return true
}

// Solve navigates to rawURL and handles Cloudflare challenge pages until they clear or time out.
func Solve(ctx context.Context, p *Page, cfg Config, rawURL string, logf func(string, ...any)) ChallengeResult {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	cfDetected := false
	status := 200
	if err := p.Navigate(ctx, rawURL, 30*time.Second); err != nil {
		logf("Navigation failed: %v", err)
		return ChallengeResult{Success: false, CFDetected: cfDetected, Status: 0}
	}
	status = p.NavigationStatus(ctx)
	if status == 0 {
		status = 200
	}
	pageURL, _ := p.URL(ctx)
	if strings.HasPrefix(pageURL, "chrome-error://") || pageURL == "about:blank" {
		logf("Navigation failed (proxy or network error) for %s", rawURL)
		return ChallengeResult{Success: false, CFDetected: cfDetected, Status: 0}
	}
	html, err := p.HTML(ctx)
	if err != nil {
		return ChallengeResult{Success: IsBypassed(ctx, p), CFDetected: cfDetected, Status: status}
	}
	if !strings.Contains(strings.ToLower(html), "cloudflare") {
		return ChallengeResult{Success: true, CFDetected: false, Status: status}
	}
	cfDetected = true
	deadline := time.Now().Add(cfg.ChallengeTimeout)
	var nextClick time.Time
	poll := cfg.ChallengePoll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	for {
		if IsBypassed(ctx, p) {
			st := p.NavigationStatus(ctx)
			if st == 0 {
				st = status
			}
			return ChallengeResult{Success: true, CFDetected: true, Status: st}
		}
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
		if !now.Before(nextClick) && p.ClickTurnstile(ctx) {
			nextClick = time.Now().Add(cfg.ClickCooldown)
		}
		select {
		case <-ctx.Done():
			return ChallengeResult{Success: false, CFDetected: cfDetected, Status: status}
		case <-time.After(poll):
		}
	}
	logf("Failed to solve Cloudflare challenge")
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
