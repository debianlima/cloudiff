// Package accesslog is the Go port of the parsing helpers in
// cloudif-access-collector.py: NPM access-log line regex, route reduction,
// client classification, source classification, timestamp normalisation and
// visitor hashing.
package accesslog

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LinePattern is the Python regex translated to RE2 syntax. Named groups keep
// the same names; `[^]]` becomes `[^\]]`.
const LinePattern = `^\[(?P<ts>[^\]]+)\]\s+-\s+(?P<upstream>\S+)\s+(?P<status>\d{3}|-)\s+-\s+(?P<method>\S+)\s+(?P<scheme>\S+)\s+(?P<host>\S+)\s+"(?P<uri>[^"]*)"\s+\[Client\s+(?P<ip>[^\]]+)\]\s+\[Length\s+(?P<length>\d+|-)\].*?"(?P<ua>[^"]*)"\s+"(?P<ref>[^"]*)"$`

const (
	tsLayout     = "02/Jan/2006:15:04:05"
	outputLayout = "2006-01-02T15:04:05Z"
)

var (
	lineRE = regexp.MustCompile(LinePattern)

	idxTS, idxUpstream, idxStatus, idxMethod, idxScheme, idxHost, idxURI, idxIP, idxLength, idxUA, idxRef = func() (int, int, int, int, int, int, int, int, int, int, int) {
		return lineRE.SubexpIndex("ts"), lineRE.SubexpIndex("upstream"), lineRE.SubexpIndex("status"),
			lineRE.SubexpIndex("method"), lineRE.SubexpIndex("scheme"), lineRE.SubexpIndex("host"),
			lineRE.SubexpIndex("uri"), lineRE.SubexpIndex("ip"), lineRE.SubexpIndex("length"),
			lineRE.SubexpIndex("ua"), lineRE.SubexpIndex("ref")
	}()
)

// Fields holds every capture of one NPM access-log line.
type Fields struct {
	TS       string
	Upstream string
	Status   string
	Method   string
	Scheme   string
	Host     string
	URI      string
	IP       string
	Length   string
	UA       string
	Ref      string
}

// ParseLine applies the NPM regex to one line (newline already removed).
func ParseLine(line string) (Fields, bool) {
	m := lineRE.FindStringSubmatch(line)
	if m == nil {
		return Fields{}, false
	}
	return Fields{
		TS:       m[idxTS],
		Upstream: m[idxUpstream],
		Status:   m[idxStatus],
		Method:   m[idxMethod],
		Scheme:   m[idxScheme],
		Host:     m[idxHost],
		URI:      m[idxURI],
		IP:       m[idxIP],
		Length:   m[idxLength],
		UA:       m[idxUA],
		Ref:      m[idxRef],
	}, true
}

// TrimLine removes the line terminator the way Python's text iteration plus
// line.rstrip('\n') does on Unix logs: trailing '\n' (and a preceding '\r').
func TrimLine(raw []byte) string {
	s := string(raw)
	s = strings.TrimRight(s, "\n")
	s = strings.TrimSuffix(s, "\r")
	return s
}

// routePrefix3 lists the first path segments that are kept up to three
// components instead of collapsing to one.
var routePrefix3 = map[string]struct{}{
	"cloudiff": {}, "cloudif": {}, "supabase": {}, "git": {}, "project": {},
}

var routePrefix1 = map[string]struct{}{
	"api": {}, "rest": {}, "auth": {}, "storage": {}, "realtime": {}, "functions": {},
}

// RouteOf mirrors route_of(uri) in Python.
func RouteOf(uri string) string {
	path := uri
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if path == "" {
		path = "/"
	}
	parts := make([]string, 0, 4)
	for _, p := range strings.Split(path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "/"
	}
	if _, ok := routePrefix1[parts[0]]; ok {
		return "/" + parts[0]
	}
	if _, ok := routePrefix3[parts[0]]; ok {
		if len(parts) > 3 {
			parts = parts[:3]
		}
		return "/" + strings.Join(parts, "/")
	}
	return "/" + parts[0]
}

var (
	botTokens    = []string{"bot", "crawler", "spider", "slurp"}
	apiTokens    = []string{"python-urllib", "curl/", "wget/", "postman", "insomnia"}
	mobileTokens = []string{"android", "iphone", "ipad", "mobile"}
)

func containsAny(s string, tokens []string) bool {
	for _, t := range tokens {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// ClientClass mirrors client_class(ua) in Python.
func ClientClass(ua string) string {
	u := strings.ToLower(ua)
	if containsAny(u, botTokens) {
		return "bot"
	}
	if containsAny(u, apiTokens) {
		return "api"
	}
	if containsAny(u, mobileTokens) {
		return "mobile"
	}
	return "browser"
}

// Private networks from Python 3.13 ipaddress._IPv4Constants._private_networks
// and _IPv6Constants._private_networks. Python's .is_private is broader than
// Go's netip.Addr.IsPrivate (documentation ranges, 0.0.0.0/8, 240.0.0.0/4,
// ::ffff:0:0/96, 2001::/23, 2002::/16, 3fff::/20, ...), so the lists are
// embedded to keep source classification identical to the collector.
var (
	v4PrivatePrefixes = []string{
		"0.0.0.0/8", "10.0.0.0/8", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.0.170/31", "192.0.2.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"240.0.0.0/4", "255.255.255.255/32",
	}
	v6PrivatePrefixes = []string{
		"::1/128", "::/128", "::ffff:0.0.0.0/96", "64:ff9b:1::/48", "100::/64",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10",
	}
	v4Private []netip.Prefix
	v6Private []netip.Prefix
)

func init() {
	for _, s := range v4PrivatePrefixes {
		v4Private = append(v4Private, netip.MustParsePrefix(s))
	}
	for _, s := range v6PrivatePrefixes {
		v6Private = append(v6Private, netip.MustParsePrefix(s))
	}
}

// SourceOf mirrors source_of(ip): internal when Python's ip_address(ip).is_private
// is true, public when it parses and is not private, unknown when it does not
// parse.
func SourceOf(ip string) string {
	if ip == "" {
		return "unknown"
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	if addr.Zone() != "" {
		addr = addr.WithZone("")
	}
	// Python 3.13 IPv6Address.is_private maps IPv4-mapped addresses to their
	// IPv4 counterpart before checking the private networks.
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	if addr.Is4() {
		for _, p := range v4Private {
			if p.Contains(addr) {
				return "internal"
			}
		}
		return "public"
	}
	for _, p := range v6Private {
		if p.Contains(addr) {
			return "internal"
		}
	}
	return "public"
}

// ParseTS mirrors parse_ts: first whitespace token, strptime
// '%d/%b/%Y:%H:%M:%S', formatted as UTC with a literal Z; any failure yields
// the current UTC time.
func ParseTS(s string, now time.Time) string {
	fields := strings.Fields(s)
	if len(fields) > 0 {
		if t, err := time.Parse(tsLayout, fields[0]); err == nil {
			return t.UTC().Format(outputLayout)
		}
		// Python strptime accepts a one-digit day for %d; Go's "02" is strict.
		if t, err := time.Parse("2/Jan/2006:15:04:05", fields[0]); err == nil {
			return t.UTC().Format(outputLayout)
		}
	}
	return now.UTC().Format(outputLayout)
}

// VisitorHash mirrors visitor(day, ip): hex(HMAC-SHA256(salt, day+"|"+ip))[:32].
func VisitorHash(salt []byte, day, ip string) string {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(day + "|" + ip))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// StatusClass mirrors the collector: first status digit + "xx", or "unknown"
// when the status field is "-".
func StatusClass(status string) string {
	if status == "-" || status == "" {
		return "unknown"
	}
	return status[:1] + "xx"
}

// LengthBytes mirrors int(length) if length.isdigit() else 0.
func LengthBytes(length string) int64 {
	if length == "" {
		return 0
	}
	for i := 0; i < len(length); i++ {
		if length[i] < '0' || length[i] > '9' {
			return 0
		}
	}
	n, err := strconv.ParseInt(length, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// Record is one parsed log line, ready for the access_daily upsert.
type Record struct {
	Day         string
	Host        string
	Route       string
	StatusClass string
	Source      string
	ClientClass string
	Visitor     string
	Bytes       int64
	LastSeen    string
}

// Parse converts one line into a Record using the full Python pipeline.
func Parse(line string, salt []byte, now time.Time) (Record, bool) {
	f, ok := ParseLine(line)
	if !ok {
		return Record{}, false
	}
	ts := ParseTS(f.TS, now)
	day := ts[:10]
	return Record{
		Day:         day,
		Host:        strings.ToLower(f.Host),
		Route:       RouteOf(f.URI),
		StatusClass: StatusClass(f.Status),
		Source:      SourceOf(f.IP),
		ClientClass: ClientClass(f.UA),
		Visitor:     VisitorHash(salt, day, f.IP),
		Bytes:       LengthBytes(f.Length),
		LastSeen:    ts,
	}, true
}
