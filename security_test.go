package goandbypasscloudflare

import (
	"net/netip"
	"strings"
	"testing"
)

func TestParseIPLiteralAndBlocking(t *testing.T) {
	cases := []struct {
		host string
		ok   bool
		want string
	}{
		{"127.0.0.1", true, "127.0.0.1"},
		{"2130706433", true, "127.0.0.1"},
		{"0x7f000001", true, "127.0.0.1"},
		{"0177.0.0.1", true, "127.0.0.1"},
		{"017700000001", true, "127.0.0.1"},
		{"1.2.3", true, "1.2.0.3"},
		{"1.2.65535", true, "1.2.255.255"},
		{"[::1]", true, "::1"},
		{"8.8.8.8", true, "8.8.8.8"},
		{"example.com", false, ""},
		{"1.2.3.4.5", false, ""},
		{"1.2.3.256", false, ""},
		{"999.1.1.1", false, ""},
		{"", false, ""},
	}
	for _, tc := range cases {
		addr, ok := parseIPLiteral(tc.host)
		if ok != tc.ok {
			t.Errorf("parseIPLiteral(%q) ok=%v, want %v", tc.host, ok, tc.ok)
			continue
		}
		if ok && addr.String() != tc.want {
			t.Errorf("parseIPLiteral(%q) = %s, want %s", tc.host, addr, tc.want)
		}
	}
	if !ipBlocked(netip.Addr{}) {
		t.Fatal("invalid address should be blocked")
	}
	for _, raw := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.1.1", "::1", "fc00::1", "fe80::1", "ff02::1", "2001:db8::1"} {
		if !ipBlocked(netip.MustParseAddr(raw)) {
			t.Errorf("%s should be blocked", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if ipBlocked(netip.MustParseAddr(raw)) {
			t.Errorf("%s should be public", raw)
		}
	}
	if ipBlocked(netip.MustParseAddr("::ffff:8.8.8.8")) {
		t.Fatal("unmapped public IPv4 should not be blocked")
	}
}

func TestURLAndProxyHelpers(t *testing.T) {
	if IsSafeURL("http://[::]/") || IsSafeURL("http://[fe80::1%25eth0]/") {
		t.Fatal("unsafe IPv6 forms allowed")
	}
	if originOf("https://example.com/path?q=1") != "https://example.com/" || originOf("https://example.com") != "https://example.com/" {
		t.Fatalf("originOf valid mismatch")
	}
	if originOf("://bad") != "" || originOf("") != "" {
		t.Fatal("originOf invalid should be empty")
	}
	for raw, want := range map[string]string{
		"http://user:pw@proxy:8080": "http://user:***@proxy:8080",
		"https://user@proxy:443":    "https://user@proxy:443",
		"proxy:8080":                "proxy:8080",
		"user:pw@proxy:8080":        "user:***@proxy:8080",
	} {
		if got := RedactProxy(raw); got != want {
			t.Errorf("RedactProxy(%q) = %q, want %q", raw, got, want)
		}
	}
	if quotePlus("a b~._-!") != "a+b~._-%21" {
		t.Fatalf("quotePlus = %q", quotePlus("a b~._-!"))
	}
	query := RedactQuery("/x?proxy=http%3A%2F%2Fu%3Apw%40p%3A1&keep=1")
	if strings.Contains(query, "pw") || !strings.Contains(query, "proxy=http") || !strings.Contains(query, "keep=1") {
		t.Fatalf("RedactQuery proxy = %q", query)
	}
	if got := RedactQuery("/x?other=1"); got != "/x?other=1" {
		t.Fatalf("non-proxy query changed: %q", got)
	}
	if got := RedactQuery("/x?PROXY=plain"); got != "/x?PROXY=plain" {
		t.Fatalf("plain proxy query changed: %q", got)
	}
	if got := RedactQuery("/x?proxy=%zz"); got != "/x?proxy=%zz" {
		t.Fatalf("malformed escape query = %q", got)
	}
	err := ErrInvalidProxy("ftp://user:secret@host")
	if !strings.Contains(err.Error(), "Invalid proxy URL") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("ErrInvalidProxy = %q", err)
	}
}
