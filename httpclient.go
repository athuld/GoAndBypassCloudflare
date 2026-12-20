package goandbypasscloudflare

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	hclient "github.com/sardanioss/httpcloak/client"
)

// httpcloakDoer adapts httpcloak's browser-fingerprinted transport to the
// fhttp request/response surface used by the mirror and download paths.
type httpcloakDoer struct {
	client *hclient.Client
	plain  *http.Client
}

func newHTTPClientWithPreset(proxy string, timeout time.Duration, followRedirects bool, preset string, extra ...hclient.Option) (mirrorDoer, error) {
	if preset == "" {
		preset = "firefox-latest"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	opts := []hclient.Option{
		hclient.WithTimeout(timeout),
		hclient.WithTLSOnly(),
	}
	if !followRedirects {
		opts = append(opts, hclient.WithoutRedirects())
	}
	if proxy != "" {
		opts = append(opts, hclient.WithProxy(proxy))
	}
	opts = append(opts, extra...)
	transport := &http.Transport{}
	if proxy != "" {
		if pu, err := url.Parse(proxy); err == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	plain := &http.Client{Transport: transport, Timeout: timeout}
	if !followRedirects {
		plain.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &httpcloakDoer{client: hclient.NewClient(preset, opts...), plain: plain}, nil
}

func (d *httpcloakDoer) doPlainWithURL(req *fhttp.Request) (*fhttp.Response, string, error) {
	var body io.Reader
	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, "", err
		}
		req.Body.Close()
		body = bytes.NewReader(data)
	}
	hreq, err := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), body)
	if err != nil {
		return nil, "", err
	}
	for key, values := range req.Header {
		for _, value := range values {
			hreq.Header.Add(key, value)
		}
	}
	resp, err := d.plain.Do(hreq)
	if err != nil {
		return nil, "", err
	}
	header := make(fhttp.Header, len(resp.Header))
	for key, values := range resp.Header {
		header[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
	}
	finalURL := req.URL.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return &fhttp.Response{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
		Proto:      resp.Proto,
		ProtoMajor: resp.ProtoMajor,
		ProtoMinor: resp.ProtoMinor,
		Header:     header,
		Body:       resp.Body,
		Request:    req,
	}, finalURL, nil
}

func (d *httpcloakDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	resp, _, err := d.doWithFinalURL(req)
	return resp, err
}

// doWithFinalURL performs the request and also returns the URL after redirects.
func (d *httpcloakDoer) doWithFinalURL(req *fhttp.Request) (*fhttp.Response, string, error) {
	if strings.EqualFold(req.URL.Scheme, "http") {
		return d.doPlainWithURL(req)
	}
	headers := make(map[string][]string, len(req.Header))
	for key, values := range req.Header {
		headers[key] = append([]string(nil), values...)
	}
	var body io.Reader
	if req.Body != nil {
		body = req.Body
	}
	hreq := &hclient.Request{
		Method:  req.Method,
		URL:     req.URL.String(),
		Headers: headers,
		Body:    body,
	}
	resp, err := d.client.Do(req.Context(), hreq)
	if err != nil {
		return nil, "", err
	}
	header := make(fhttp.Header, len(resp.Headers))
	for key, values := range resp.Headers {
		canonical := http.CanonicalHeaderKey(key)
		header[canonical] = append(header[canonical], values...)
	}
	finalURL := resp.FinalURL
	if finalURL == "" {
		finalURL = req.URL.String()
	}
	return &fhttp.Response{
		Status:     fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode)),
		StatusCode: resp.StatusCode,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     header,
		Body:       resp.Body,
		Request:    req,
	}, finalURL, nil
}

func (d *httpcloakDoer) Close() {
	if d.client != nil {
		d.client.Close()
	}
	if d.plain != nil {
		if tr, ok := d.plain.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
}

// tlsPresetForConfig selects a TLS fingerprint matching the active browser
// family. Camoufox is Firefox-based, so it uses httpcloak's Firefox profile.
func tlsPresetForConfig(cfg Config) string {
	if preset := strings.TrimSpace(cfg.TLSProfile); preset != "" {
		return preset
	}
	if _, kind, err := FindBrowser(cfg.BrowserPath); err == nil && kind == browserKindChromium {
		return "chrome-latest"
	}
	return "firefox-latest"
}
