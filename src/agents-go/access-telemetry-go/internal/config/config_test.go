package config

import (
	"strings"
	"testing"
)

func lookupFrom(m map[string]string) Lookup {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadAPIDefaults(t *testing.T) {
	cfg, err := loadAPI(lookupFrom(map[string]string{"CLOUDIF_ACCESS_TOKEN": "tok"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB != DefaultDB || cfg.Host != DefaultHost || cfg.Port != DefaultPort {
		t.Errorf("defaults: %+v", cfg)
	}
	if cfg.Token != "tok" {
		t.Errorf("token: %q", cfg.Token)
	}
	if len(cfg.Allowed) != 2 || !cfg.IsAllowed("127.0.0.1") || !cfg.IsAllowed("10.62.92.7") || cfg.IsAllowed("10.62.91.25") {
		t.Errorf("allowed defaults: %v", cfg.Allowed)
	}
}

func TestLoadAPICustomAllowed(t *testing.T) {
	cfg, err := loadAPI(lookupFrom(map[string]string{
		"CLOUDIF_ACCESS_TOKEN":   "t",
		"CLOUDIF_ACCESS_HOST":    "10.62.91.25",
		"CLOUDIF_ACCESS_PORT":    "18210",
		"CLOUDIF_ACCESS_DB":      "/tmp/x.db",
		"CLOUDIF_ACCESS_ALLOWED": " 127.0.0.1 , 10.62.91.3,10.62.92.7,,10.62.91.3 ",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "10.62.91.25" || cfg.Port != 18210 || cfg.DB != "/tmp/x.db" {
		t.Errorf("cfg: %+v", cfg)
	}
	want := []string{"127.0.0.1", "10.62.91.3", "10.62.92.7"}
	if strings.Join(cfg.Allowed, ",") != strings.Join(want, ",") {
		t.Errorf("allowed=%v want %v", cfg.Allowed, want)
	}
	if !cfg.IsAllowed("10.62.91.3") || cfg.IsAllowed("10.62.91.30") {
		t.Errorf("exact match failed: %v", cfg.Allowed)
	}
}

func TestLoadAPIErrors(t *testing.T) {
	if _, err := loadAPI(lookupFrom(map[string]string{})); err == nil {
		t.Error("missing token should fail")
	}
	if _, err := loadAPI(lookupFrom(map[string]string{"CLOUDIF_ACCESS_TOKEN": "t", "CLOUDIF_ACCESS_PORT": "abc"})); err == nil {
		t.Error("bad port should fail")
	}
	// Empty token is allowed when the variable is present, like os.environ[...].
	if _, err := loadAPI(lookupFrom(map[string]string{"CLOUDIF_ACCESS_TOKEN": ""})); err != nil {
		t.Errorf("empty token present should load: %v", err)
	}
}

func TestLoadCollector(t *testing.T) {
	if _, err := loadCollector(lookupFrom(map[string]string{})); err == nil {
		t.Error("missing salt should fail")
	}
	cfg, err := loadCollector(lookupFrom(map[string]string{"CLOUDIF_ACCESS_SALT": "s"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB != DefaultDB || cfg.LogDir != DefaultLogDir || cfg.Salt != "s" {
		t.Errorf("collector cfg: %+v", cfg)
	}
}

func TestLoadPush(t *testing.T) {
	if _, err := loadPush(lookupFrom(map[string]string{})); err == nil {
		t.Error("missing ingest token should fail")
	}
	cfg, err := loadPush(lookupFrom(map[string]string{
		"CLOUDIF_ACCESS_INGEST_TOKEN": "it",
		"CLOUDIF_ACCESS_PUSH_DAYS":    "100",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Days != 90 || cfg.URL != DefaultIngestURL || cfg.SourceHost != DefaultSource || cfg.Token != "it" {
		t.Errorf("push cfg: %+v", cfg)
	}
	if _, err := loadPush(lookupFrom(map[string]string{
		"CLOUDIF_ACCESS_INGEST_TOKEN": "it",
		"CLOUDIF_ACCESS_PUSH_DAYS":    "abc",
	})); err == nil {
		t.Error("invalid push days should fail")
	}
}

func TestParseDays(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"7", 7, true}, {"0", 1, true}, {"-5", 1, true}, {"100", 90, true},
		{" 30 ", 30, true}, {"+4", 4, true}, {"07", 7, true}, {"1_0", 10, true},
		{"999999999999999999999999999999", 90, true},
		{"-999999999999999999999999999999", 1, true},
		{"abc", 0, false}, {"", 0, false}, {"7.0", 0, false}, {"_7", 0, false},
	}
	for _, tc := range cases {
		got, err := ParseDays(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("ParseDays(%q) err=%v want ok=%v", tc.in, err, tc.ok)
			continue
		}
		if tc.ok && got != tc.want {
			t.Errorf("ParseDays(%q)=%d want %d", tc.in, got, tc.want)
		}
	}
}
