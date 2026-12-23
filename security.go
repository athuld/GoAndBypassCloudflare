package goandbypasscloudflare

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

const (
	DEFAULT_CACHE_FILE     = "cf_cookie_cache.json"
	CLICK_COOLDOWN_SECONDS = 3
	proxySchemes           = "Proxy must start with http://, https://, socks4://, or socks5://"
)

var proxySchemesList = []string{"http://", "https://", "socks4://", "socks5://"}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"), netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("::ffff:0:0/96"), netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"), netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func ipBlocked(addr netip.Addr) bool {
	return ipBlockedWithAllowlist(addr, nil)
}

func ipBlockedWithAllowlist(addr netip.Addr, allow []netip.Prefix) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return true
	}
	for _, p := range allow {
		if p.Contains(addr) {
			return false
		}
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// parseTrustedCIDRs parses comma-separated CIDRs; invalid entries are ignored.
func parseTrustedCIDRs(entries []string) []netip.Prefix {
	var out []netip.Prefix
	for _, entry := range entries {
		for _, raw := range strings.Split(entry, ",") {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			p, err := netip.ParsePrefix(raw)
			if err != nil {
				continue
			}
			out = append(out, p.Masked())
		}
	}
	return out
}

// parseIPLiteral understands dotted, integer, hex and octal IPv4 forms plus IPv6.
func parseIPLiteral(host string) (netip.Addr, bool) {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr, true
	}
	if n, err := strconv.ParseUint(h, 0, 64); err == nil {
		if n <= 0xffffffff {
			return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), true
		}
		var b [16]byte
		for i := 15; i >= 0; i-- {
			b[i] = byte(n)
			n >>= 8
		}
		return netip.AddrFrom16(b), true
	}
	if ip := parseLegacyIPv4(h); ip.IsValid() {
		return ip, true
	}
	return netip.Addr{}, false
}

// parseLegacyIPv4 mimics inet_aton: 1-4 parts, each decimal, octal (leading 0)
// or hex (0x); the final part fills all remaining bytes.
func parseLegacyIPv4(h string) netip.Addr {
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return netip.Addr{}
		}
		v, err := strconv.ParseUint(p, 0, 32)
		if err != nil {
			return netip.Addr{}
		}
		vals[i] = v
	}
	var n uint64
	for i := 0; i < len(vals)-1; i++ {
		if vals[i] > 0xff {
			return netip.Addr{}
		}
		n |= vals[i] << (8 * (3 - i))
	}
	last := vals[len(vals)-1]
	remBits := uint(8 * (4 - (len(vals) - 1)))
	if remBits < 64 && last >= 1<<remBits {
		return netip.Addr{}
	}
	n |= last
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// IsSafeURL reports whether a URL targets a public host. It fails closed on
// unparseable URLs, blocked IP literals and DNS failures.
func IsSafeURL(rawURL string) bool {
	return isSafeURL(rawURL, nil)
}

func isSafeURL(rawURL string, allow []netip.Prefix) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Scheme, "file") {
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if addr, ok := parseIPLiteral(host); ok {
		return !ipBlockedWithAllowlist(addr, allow)
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok || ipBlockedWithAllowlist(addr, allow) {
			return false
		}
	}
	return true
}

func validProxy(proxy string) bool {
	if proxy == "" {
		return true
	}
	for _, s := range proxySchemesList {
		if strings.HasPrefix(proxy, s) {
			return true
		}
	}
	return false
}

// RedactProxy replaces a proxy password with *** while keeping the rest intact.
func RedactProxy(proxy string) string {
	if proxy == "" || !strings.Contains(proxy, "@") {
		return proxy
	}
	scheme, rest := "", proxy
	if i := strings.Index(proxy, "://"); i >= 0 {
		scheme, rest = proxy[:i], proxy[i+3:]
	}
	at := strings.LastIndex(rest, "@")
	userinfo, hostport := rest[:at], rest[at+1:]
	if strings.Contains(userinfo, ":") {
		userinfo = strings.SplitN(userinfo, ":", 2)[0] + ":***"
	}
	if scheme != "" {
		return scheme + "://" + userinfo + "@" + hostport
	}
	return userinfo + "@" + hostport
}

// RedactQuery keeps proxy credentials in request URLs out of access logs.
func RedactQuery(path string) string {
	base, query, ok := strings.Cut(path, "?")
	if !ok || !strings.Contains(strings.ToLower(query), "proxy") {
		return path
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		rawName, rawVal, _ := strings.Cut(part, "=")
		name, err1 := url.QueryUnescape(rawName)
		val, err2 := url.QueryUnescape(rawVal)
		if err1 != nil || err2 != nil {
			continue
		}
		if strings.EqualFold(name, "proxy") {
			val = RedactProxy(val)
		}
		parts[i] = quotePlus(name) + "=" + quotePlus(val)
	}
	return base + "?" + strings.Join(parts, "&")
}

// quotePlus percent-encodes a query value using form encoding rules.
func quotePlus(s string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_.-~"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if strings.IndexByte(unreserved, c) >= 0 {
			b.WriteByte(c)
		} else if c == ' ' {
			b.WriteByte('+')
		} else {
			b.WriteString("%")
			const hex = "0123456789ABCDEF"
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// ErrInvalidProxy is returned when a proxy URL does not use a supported scheme.
func ErrInvalidProxy(proxy string) error {
	return errors.New("Invalid proxy URL: must start with http://, https://, socks4://, or socks5:// (got " + RedactProxy(proxy) + ")")
}

func originOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}

func cacheKey(rawURL, proxy string) string {
	host := ""
	if u, err := url.Parse(rawURL); err == nil {
		host = u.Host
	}
	return md5Hex(host + "\x00" + proxy)
}
