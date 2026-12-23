package goandbypasscloudflare

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestAPIResponseTypesAndConstants(t *testing.T) {
	var nilResp *FlareResponse
	if nilResp.IsError() {
		t.Fatal("nil FlareResponse should not be an error")
	}
	if (&FlareResponse{Status: "ok"}).IsError() {
		t.Fatal("ok response reported as error")
	}
	if !(&FlareResponse{Status: "error"}).IsError() {
		t.Fatal("error response not detected")
	}
	if DefaultHost != "0.0.0.0" || DefaultPort != 8191 || DefaultListenAddr != "0.0.0.0:8191" || DefaultBaseURL != "http://localhost:8191" {
		t.Fatalf("defaults changed")
	}
	for got, want := range map[string]string{
		FlareCmdSessionsCreate:  "sessions.create",
		FlareCmdSessionsList:    "sessions.list",
		FlareCmdSessionsDestroy: "sessions.destroy",
		FlareCmdRequestGet:      "request.get",
		FlareCmdRequestPost:     "request.post",
		HeaderCookiesCount:      "x-cf-bypasser-cookies",
		HeaderUserAgent:         "x-cf-bypasser-user-agent",
		HeaderFinalURL:          "x-cf-bypasser-final-url",
		HeaderProcessingTime:    "x-processing-time-ms",
		HeaderVersion:           "x-cf-bypasser-version",
		HeaderCacheBypassed:     "x-cache-bypassed",
		HeaderAuthToken:         "x-auth-token",
		HeaderHostname:          "x-hostname",
		HeaderProxy:             "x-proxy",
		HeaderBypassCache:       "x-bypass-cache",
		HeaderRequestID:         "X-Request-ID",
	} {
		if got != want {
			t.Errorf("constant = %q, want %q", got, want)
		}
	}
}

func TestAPIRequestShapeMarshalling(t *testing.T) {
	post := ""
	raw, err := json.Marshal(FlareRequest{Cmd: FlareCmdRequestPost, URL: "https://example.com", PostData: &post})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["postData"] != "" {
		t.Fatalf("empty postData pointer must be serialized, got %v", decoded)
	}
	raw, err = json.Marshal(FlareRequest{Cmd: FlareCmdRequestGet, URL: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	decoded = map[string]any{}
	_ = json.Unmarshal(raw, &decoded)
	if _, exists := decoded["postData"]; exists {
		t.Fatal("absent postData should be omitted")
	}
	// JSON tags round-trip request/response structs.
	for _, v := range []any{
		HealthResponse{Status: "ok"},
		ErrorResponse{Detail: "bad"},
		ValidationErrorResponse{Detail: []ValidationErrorItem{{Loc: []any{"query", "url"}, Msg: "bad", Type: "value_error"}}},
		CookiesRequest{URL: "https://example.com", BypassCookieCache: true},
		CookiesResponse{Cookies: map[string]string{"a": "b"}, UserAgent: "ua"},
		HTMLRequest{URL: "https://example.com"},
		HTMLResponse{HTML: "<html></html>", StatusCode: 200, FinalURL: "https://example.com/", UserAgent: "ua", CookieCount: 1, ProcessingTimeMS: 5},
		FetchRequest{URL: "https://example.com"},
		FetchResponse{Body: []byte("x"), StatusCode: 200, ContentType: "text/plain", FinalURL: "https://example.com/", UserAgent: "ua", CookieCount: 1, ProcessingTimeMS: 5},
		TurnstileResponse{Token: "tok", UserAgent: "ua", ElapsedTime: 1.2, SiteKey: "k", URL: "https://example.com"},
		CacheClearResponse{Status: "success", Message: "done"},
		FlareProxy{URL: "http://proxy:8080", Username: "u", Password: "p"},
		FlareSolution{URL: "https://example.com", Status: 200, Response: &post},
		FlareIndexResponse{Msg: "ready", Version: "1", UserAgent: "ua"},
		PoolStats{Total: 1, Browsers: []BrowserStats{}},
		CacheStats{CachedEntries: 1, Hostnames: []string{"example.com"}},
		TurnstileRequest{URL: "https://example.com", SiteKey: "k"},
	} {
		if _, err := json.Marshal(v); err != nil {
			t.Errorf("marshal %T: %v", v, err)
		}
	}
}

func TestAPIErrorAndDeterministicError(t *testing.T) {
	var nilErr *APIError
	if nilErr.Error() != "<nil>" {
		t.Fatalf("nil APIError = %q", nilErr.Error())
	}
	err := &APIError{StatusCode: 404, Detail: "not found"}
	if err.Error() != "GoAndBypassCloudflare API error 404: not found" {
		t.Fatalf("APIError.Error() = %q", err.Error())
	}
	err = &APIError{StatusCode: 503}
	if err.Error() != "GoAndBypassCloudflare API error 503: Service Unavailable" {
		t.Fatalf("fallback APIError.Error() = %q", err.Error())
	}
	wrapped := errors.Join(errors.New("outer"), &APIError{StatusCode: 500, Detail: "boom"})
	if !IsAPIError(wrapped) || IsAPIError(errors.New("plain")) || IsAPIError(nil) {
		t.Fatal("IsAPIError mismatch")
	}
	det := &DeterministicError{Err: errors.New("fatal")}
	if det.Error() != "fatal" || !errors.Is(det, det.Err) {
		t.Fatalf("DeterministicError mismatch: %v", det)
	}
	if !isDeterministicErr(det) || isDeterministicErr(errors.New("plain")) {
		t.Fatal("isDeterministicErr mismatch")
	}
	var apiErr *APIError
	header := http.Header{"X-Test": []string{"1"}}
	_ = apiError(400, header, []byte(`{"detail":"missing"}`))
	_ = apiErr
	if e := apiError(400, header, []byte(`{"detail":"missing"}`)); e.Detail != "missing" || e.StatusCode != 400 || e.Header.Get("X-Test") != "1" {
		t.Fatalf("single detail APIError = %+v", e)
	}
	if e := apiError(422, header, []byte(`{"detail":[{"loc":["query","url"],"msg":"required","type":"missing"}]}`)); len(e.Validation) != 1 || e.Detail != "required" {
		t.Fatalf("validation APIError = %+v", e)
	}
	if e := apiError(500, header, []byte(`{"status":"error","message":"Error: boom"}`)); e.Flare == nil || e.Detail != "boom" {
		t.Fatalf("flare APIError = %+v", e)
	}
	if e := apiError(500, header, []byte("plain failure\n")); e.Detail != "plain failure" || e.Flare != nil {
		t.Fatalf("text APIError = %+v", e)
	}
	if e := apiError(500, header, []byte("   ")); e.Detail != "" {
		t.Fatalf("blank APIError = %+v", e)
	}
	if !strings.Contains(apiError(500, header, []byte(`{"detail":"`+strings.Repeat("x", 100)+`"}`)).Detail, "xxxx") {
		t.Fatal("long detail lost")
	}
}
