package accesslog

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

type goldenFile struct {
	Lines []struct {
		Line     string `json:"line"`
		Match    bool   `json:"match"`
		Expected *struct {
			TS          string `json:"ts"`
			Day         string `json:"day"`
			Host        string `json:"host"`
			Route       string `json:"route"`
			StatusClass string `json:"status_class"`
			Source      string `json:"source"`
			ClientClass string `json:"client_class"`
			Visitor     string `json:"visitor"`
			Bytes       int64  `json:"bytes"`
			LastSeen    string `json:"last_seen"`
		} `json:"expected"`
	} `json:"lines"`
	Routes   map[string]string `json:"routes"`
	Clients  map[string]string `json:"clients"`
	IPs      map[string]string `json:"ips"`
	TS       map[string]string `json:"ts"`
	Visitors []struct {
		Day  string `json:"day"`
		IP   string `json:"ip"`
		Hash string `json:"hash"`
	} `json:"visitors"`
}

func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var g goldenFile
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	return g
}

func TestGoldenVectorsAgainstPython(t *testing.T) {
	g := loadGolden(t)
	salt := []byte("golden-salt")
	now := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)

	for _, c := range g.Lines {
		fields, ok := ParseLine(c.Line)
		if ok != c.Match {
			t.Errorf("ParseLine(%q) match=%v want %v", c.Line, ok, c.Match)
			continue
		}
		if !ok {
			continue
		}
		// Guard the non-status regex groups that Python captures too.
		if fields.TS != "" && c.Expected != nil && strings.Contains(c.Line, fields.TS) == false {
			t.Errorf("ts capture not part of line: %q", fields.TS)
		}
		rec, ok := Parse(c.Line, salt, now)
		if !ok {
			t.Errorf("Parse(%q) failed", c.Line)
			continue
		}
		e := c.Expected
		if rec.LastSeen != e.LastSeen || rec.Day != e.Day || rec.Host != e.Host ||
			rec.Route != e.Route || rec.StatusClass != e.StatusClass ||
			rec.Source != e.Source || rec.ClientClass != e.ClientClass ||
			rec.Visitor != e.Visitor || rec.Bytes != e.Bytes {
			t.Errorf("Parse(%q)\n got %+v\nwant ts=%s day=%s host=%s route=%s sc=%s src=%s cc=%s visitor=%s bytes=%d",
				c.Line, rec, e.LastSeen, e.Day, e.Host, e.Route, e.StatusClass, e.Source, e.ClientClass, e.Visitor, e.Bytes)
		}
	}
	for uri, want := range g.Routes {
		if got := RouteOf(uri); got != want {
			t.Errorf("RouteOf(%q)=%q want %q", uri, got, want)
		}
	}
	for ua, want := range g.Clients {
		if got := ClientClass(ua); got != want {
			t.Errorf("ClientClass(%q)=%q want %q", ua, got, want)
		}
	}
	for ip, want := range g.IPs {
		if got := SourceOf(ip); got != want {
			t.Errorf("SourceOf(%q)=%q want %q", ip, got, want)
		}
	}
	for ts, want := range g.TS {
		if got := ParseTS(ts, now); got != want {
			t.Errorf("ParseTS(%q)=%q want %q", ts, got, want)
		}
	}
	for _, v := range g.Visitors {
		if got := VisitorHash(salt, v.Day, v.IP); got != v.Hash {
			t.Errorf("VisitorHash(%s,%s)=%s want %s", v.Day, v.IP, got, v.Hash)
		}
	}
}

func TestParseTSFallbackAndFormats(t *testing.T) {
	now := time.Date(2026, 12, 21, 2, 3, 4, 0, time.UTC)
	if got := ParseTS("garbage", now); got != "2026-12-21T02:03:04Z" {
		t.Errorf("fallback=%q", got)
	}
	if got := ParseTS("", now); got != "2026-12-21T02:03:04Z" {
		t.Errorf("empty fallback=%q", got)
	}
	// Extra fields after the date (timezone) are ignored like s.split()[0].
	if got := ParseTS("21/Dec/2026:02:15:18 +0000", now); got != "2026-12-21T02:15:18Z" {
		t.Errorf("valid=%q", got)
	}
	// Python strptime accepts a non-padded day.
	if got := ParseTS("1/Jan/2026:00:00:00 +0000", now); got != "2026-01-01T00:00:00Z" {
		t.Errorf("short day=%q", got)
	}
}

func TestTrimLine(t *testing.T) {
	cases := map[string]string{
		"abc\n":      "abc",
		"abc\r\n":    "abc",
		"abc":        "abc",
		"\n":         "",
		"a\n\n":      "a",
		"a\rb\n":     "a\rb",
		"line\r\r\n": "line\r",
	}
	for in, want := range cases {
		if got := TrimLine([]byte(in)); got != want {
			t.Errorf("TrimLine(%q)=%q want %q", in, got, want)
		}
	}
}

func TestStatusAndLength(t *testing.T) {
	if StatusClass("404") != "4xx" || StatusClass("-") != "unknown" || StatusClass("") != "unknown" {
		t.Error("StatusClass mismatch")
	}
	if LengthBytes("-") != 0 || LengthBytes("") != 0 || LengthBytes("12a") != 0 || LengthBytes("10314") != 10314 {
		t.Error("LengthBytes mismatch")
	}
}
