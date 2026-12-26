package goandbypasscloudflare

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync/atomic"
	"time"
)

// TurnstileRequest is the input for solving a standalone Turnstile widget.
type TurnstileRequest struct {
	URL      string `json:"url"`
	SiteKey  string `json:"sitekey"`
	Action   string `json:"action,omitempty"`
	CData    string `json:"cdata,omitempty"`
	PageData string `json:"pagedata,omitempty"`
	Proxy    string `json:"proxy,omitempty"`
}

// TurnstileResult is returned by the solver; failures carry Error.
type TurnstileResult struct {
	Success        bool
	Blocked        bool
	Token          string
	Error          string
	ElapsedSeconds float64
}

const turnstileTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>Cloudflare Turnstile</title>
    <script src="https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit" async defer></script>
    <style>
        html, body { margin: 0; padding: 0; width: 100%; height: 100%; display: flex; align-items: center; justify-content: center; background-color: #f7f7f7; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; }
        #turnstile-container { min-height: 70px; display: flex; align-items: center; justify-content: center; }
    </style>
</head>
<body>
    <div id="turnstile-container"></div>
    <script>
        window.turnstileToken = null;
        window.turnstileError = null;
        window.turnstileRendered = false;
        window.cfbParams = {
            sitekey: __SITEKEY__,
            callback: function(token) { window.turnstileToken = token; },
            'error-callback': function(code) { window.turnstileError = String(code || 'turnstile_error'); },
            'expired-callback': function() { window.turnstileError = 'turnstile_expired'; },
            'timeout-callback': function() { window.turnstileError = 'turnstile_timeout'; }
        };
        (function() {
            const action = __ACTION__;
            if (action) window.cfbParams.action = action;
            const cdata = __CDATA__;
            if (cdata) window.cfbParams.cData = cdata;
            const pagedata = __PAGEDATA__;
            if (pagedata) window.cfbParams.chlPageData = pagedata;
        })();
        function initTurnstile() {
            if (typeof turnstile === 'undefined') { setTimeout(initTurnstile, 50); return; }
            try {
                window.turnstileWidgetId = turnstile.render('#turnstile-container', window.cfbParams);
                window.turnstileRendered = true;
            } catch (err) {
                window.turnstileError = String(err && err.message ? err.message : err);
            }
        }
        if (document.readyState === 'loading') { document.addEventListener('DOMContentLoaded', initTurnstile); } else { initTurnstile(); }
    </script>
</body>
</html>
`

func turnstileJSValue(s string) string {
	if s == "" {
		return "null"
	}
	return jsString(s)
}

// RenderTurnstileHTML produces the minimal widget page with safely escaped parameters.
func RenderTurnstileHTML(sitekey, action, cdata, pagedata string) string {
	r := strings.NewReplacer(
		"__SITEKEY__", jsString(sitekey),
		"__ACTION__", turnstileJSValue(action),
		"__CDATA__", turnstileJSValue(cdata),
		"__PAGEDATA__", turnstileJSValue(pagedata),
	)
	return r.Replace(turnstileTemplate)
}

func turnstileFallbackJS(sitekey, action, cdata, pagedata string) string {
	js := `(function(){
		document.body.innerHTML = '<div id="turnstile-container"></div>';
		window.turnstileToken = null; window.turnstileError = null; window.turnstileRendered = false;
		window.cfbParams = {
			sitekey: ` + jsString(sitekey) + `,
			callback: function(token) { window.turnstileToken = token; },
			'error-callback': function(code) { window.turnstileError = String(code || 'turnstile_error'); },
			'expired-callback': function() { window.turnstileError = 'turnstile_expired'; },
			'timeout-callback': function() { window.turnstileError = 'turnstile_timeout'; }
		};
		const action = ` + turnstileJSValue(action) + `; if (action) window.cfbParams.action = action;
		const cdata = ` + turnstileJSValue(cdata) + `; if (cdata) window.cfbParams.cData = cdata;
		const pagedata = ` + turnstileJSValue(pagedata) + `; if (pagedata) window.cfbParams.chlPageData = pagedata;
		window.initTurnstileFallback = function() {
			if (typeof turnstile === 'undefined') { setTimeout(window.initTurnstileFallback, 50); return; }
			try { window.turnstileWidgetId = turnstile.render('#turnstile-container', window.cfbParams); window.turnstileRendered = true; }
			catch (err) { window.turnstileError = String(err && err.message ? err.message : err); }
		};
		const s = document.createElement('script');
		s.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?onload=initTurnstileFallback';
		s.async = true; s.defer = true; document.head.appendChild(s);
	})()`
	return js
}

// InjectAndSolveTurnstile serves the widget HTML for the target origin via Fetch
// interception, lets the real Turnstile script run, and polls for the token.
func InjectAndSolveTurnstile(ctx context.Context, p *Page, cfg Config, req TurnstileRequest, timeout time.Duration) TurnstileResult {
	start := time.Now()
	fail := func(err string) TurnstileResult {
		return TurnstileResult{Success: false, Error: err, ElapsedSeconds: time.Since(start).Seconds()}
	}
	if timeout <= 0 {
		timeout = cfg.TurnstileTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	html := RenderTurnstileHTML(req.SiteKey, req.Action, req.CData, req.PageData)
	conn := p.browser.conn
	fulfilled := atomic.Bool{}
	eval := p.Eval
	evalString := p.EvalString
	if p.browser.kind == browserKindCamoufox {
		eval = p.EvalMainWorld
		evalString = func(ctx context.Context, expression string) (string, error) {
			raw, err := p.EvalMainWorld(ctx, expression)
			if err != nil {
				return "", err
			}
			return rawJSONString(raw)
		}
	}

	// Camoufox's Juggler bridge does not forward Fetch interception reliably, so
	// it uses the widget-page fallback path directly after navigation.
	if p.browser.kind != browserKindCamoufox {
		origin := strings.TrimRight(originOf(req.URL), "/")
		events, cancelSub := conn.subscribe(p.sessionID, "Fetch.requestPaused")
		defer cancelSub()
		handlerCtx, stopHandler := context.WithCancel(ctx)
		defer stopHandler()
		go func() {
			for {
				select {
				case <-handlerCtx.Done():
					return
				case <-events.done:
					return
				case raw := <-events.ch:
					var ev struct {
						RequestID    string `json:"requestId"`
						ResourceType string `json:"resourceType"`
						Request      struct {
							URL string `json:"url"`
						} `json:"request"`
					}
					if json.Unmarshal(raw, &ev) != nil || ev.RequestID == "" {
						continue
					}
					u := ev.Request.URL
					isDoc := ev.ResourceType == "Document"
					matches := isDoc && strings.HasPrefix(strings.TrimRight(u, "/"), origin) && !strings.Contains(u, "challenges.cloudflare.com")
					if matches {
						fulfilled.Store(true)
						_ = conn.CallCtx(handlerCtx, p.sessionID, "Fetch.fulfillRequest", map[string]any{
							"requestId": ev.RequestID, "responseCode": 200,
							"responseHeaders": []map[string]string{
								{"name": "Content-Type", "value": "text/html; charset=utf-8"},
								{"name": "Cache-Control", "value": "no-cache, no-store, must-revalidate"},
							},
							"body": base64.StdEncoding.EncodeToString([]byte(html)),
						}, nil)
					} else {
						_ = conn.CallCtx(handlerCtx, p.sessionID, "Fetch.continueRequest", map[string]any{"requestId": ev.RequestID}, nil)
					}
				}
			}
		}()
		if err := p.call(ctx, "Fetch.enable", map[string]any{
			"patterns": []map[string]any{{"urlPattern": "*", "resourceType": "Document", "requestStage": "Request"}},
		}, nil); err != nil {
			return fail(err.Error())
		}
		defer func() {
			stopHandler()
			dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer dcancel()
			_ = conn.CallCtx(dctx, p.sessionID, "Fetch.disable", nil, nil)
		}()
	}

	navTimeout := timeout
	if navTimeout > 30*time.Second {
		navTimeout = 30 * time.Second
	}
	if navTimeout < time.Second {
		navTimeout = time.Second
	}
	_ = p.Navigate(ctx, req.URL, navTimeout)
	if title, pageHTML, _, err := p.ContentState(ctx); err == nil && isHardBlockDocument(title, pageHTML) {
		return TurnstileResult{Success: false, Blocked: true, Error: msgCloudflareBlocked, ElapsedSeconds: time.Since(start).Seconds()}
	}

	if p.browser.kind == browserKindCamoufox || !fulfilled.Load() {
		rendered, err := evalString(ctx, "String(Boolean(window.turnstileRendered || window.turnstileToken))")
		if err != nil || rendered != "true" {
			_, _ = eval(ctx, turnstileFallbackJS(req.SiteKey, req.Action, req.CData, req.PageData))
		}
	}
	deadline := start.Add(timeout)
	poll := cfg.TurnstilePoll
	if poll <= 0 {
		poll = 200 * time.Millisecond
	}
	cooldown := cfg.ClickCooldown
	if cooldown <= 0 {
		cooldown = 3 * time.Second
	}
	var nextClick time.Time
	for time.Now().Before(deadline) {
		raw, err := eval(ctx, "window.turnstileToken")
		if err == nil {
			var token string
			if json.Unmarshal(raw, &token) == nil && token != "" {
				return TurnstileResult{Success: true, Token: token, ElapsedSeconds: time.Since(start).Seconds()}
			}
		}
		rawErr, err := eval(ctx, "window.turnstileError")
		if err == nil {
			var tErr string
			if json.Unmarshal(rawErr, &tErr) == nil && tErr != "" {
				return fail(tErr)
			}
		}
		if !time.Now().Before(nextClick) && p.ClickTurnstile(ctx) {
			nextClick = time.Now().Add(cooldown)
		}
		select {
		case <-ctx.Done():
			return fail("timeout")
		case <-time.After(poll):
		}
	}
	return fail("timeout")
}
