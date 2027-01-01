// Package config loads the environment contract shared with the Python
// implementation (cloudif-access-api.py, cloudif-access-collector.py and
// cloudif-access-push.py). Defaults and required variables match the Python
// scripts exactly; nothing is read from files or flags.
package config

import (
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Lookup matches os.LookupEnv and is injectable for tests.
type Lookup func(string) (string, bool)

// API holds the settings used by the HTTP API.
type API struct {
	DB      string
	Token   string
	Host    string
	Port    int
	Allowed []string
	allowed map[string]struct{}
}

// IsAllowed reports whether ip is in CLOUDIF_ACCESS_ALLOWED. The comparison is
// an exact string match, as in the Python set membership test.
func (c API) IsAllowed(ip string) bool {
	_, ok := c.allowed[ip]
	return ok
}

// Collector holds the settings used by the log collector.
type Collector struct {
	DB     string
	LogDir string
	Salt   string
}

// Push holds the settings used by the push one-shot.
type Push struct {
	DB         string
	URL        string
	Token      string
	Days       int
	SourceHost string
}

const (
	DefaultDB        = "/var/lib/cloudif/access-telemetry/access.db"
	DefaultHost      = "10.62.91.3"
	DefaultPort      = 18210
	DefaultAllowed   = "127.0.0.1,10.62.92.7"
	DefaultLogDir    = "/srv/cloudif/proxy/npm/data/logs"
	DefaultIngestURL = "http://10.62.92.7:18094/cloudiff/internal/access-ingest"
	DefaultPushDays  = 7
	DefaultSource    = "mauricio"
)

func envLookup() Lookup { return os.LookupEnv }

func getDefault(l Lookup, key, def string) string {
	if v, ok := l(key); ok {
		return v
	}
	return def
}

func splitAllowed(raw string) []string {
	out := make([]string, 0, 4)
	seen := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

// LoadAPI reads and validates the API environment.
func LoadAPI() (API, error) {
	return loadAPI(envLookup())
}

func loadAPI(l Lookup) (API, error) {
	cfg := API{
		DB:   getDefault(l, "CLOUDIF_ACCESS_DB", DefaultDB),
		Host: getDefault(l, "CLOUDIF_ACCESS_HOST", DefaultHost),
	}
	token, ok := l("CLOUDIF_ACCESS_TOKEN")
	if !ok {
		return API{}, errors.New("CLOUDIF_ACCESS_TOKEN nao definido")
	}
	cfg.Token = token
	portRaw := getDefault(l, "CLOUDIF_ACCESS_PORT", strconv.Itoa(DefaultPort))
	port, err := strconv.Atoi(strings.TrimSpace(portRaw))
	if err != nil {
		return API{}, fmt.Errorf("CLOUDIF_ACCESS_PORT invalido: %q", portRaw)
	}
	cfg.Port = port
	cfg.Allowed = splitAllowed(getDefault(l, "CLOUDIF_ACCESS_ALLOWED", DefaultAllowed))
	cfg.allowed = make(map[string]struct{}, len(cfg.Allowed))
	for _, ip := range cfg.Allowed {
		cfg.allowed[ip] = struct{}{}
	}
	return cfg, nil
}

// LoadCollector reads and validates the collector environment.
func LoadCollector() (Collector, error) {
	return loadCollector(envLookup())
}

func loadCollector(l Lookup) (Collector, error) {
	cfg := Collector{
		DB:     getDefault(l, "CLOUDIF_ACCESS_DB", DefaultDB),
		LogDir: getDefault(l, "CLOUDIF_ACCESS_LOGDIR", DefaultLogDir),
	}
	salt, ok := l("CLOUDIF_ACCESS_SALT")
	if !ok {
		return Collector{}, errors.New("CLOUDIF_ACCESS_SALT nao definido")
	}
	cfg.Salt = salt
	return cfg, nil
}

// LoadPush reads and validates the push environment.
func LoadPush() (Push, error) {
	return loadPush(envLookup())
}

func loadPush(l Lookup) (Push, error) {
	cfg := Push{
		DB:         getDefault(l, "CLOUDIF_ACCESS_DB", DefaultDB),
		URL:        getDefault(l, "CLOUDIF_ACCESS_INGEST_URL", DefaultIngestURL),
		SourceHost: getDefault(l, "CLOUDIF_ACCESS_PUSH_SOURCE_HOST", DefaultSource),
	}
	token, ok := l("CLOUDIF_ACCESS_INGEST_TOKEN")
	if !ok {
		return Push{}, errors.New("CLOUDIF_ACCESS_INGEST_TOKEN nao definido")
	}
	cfg.Token = token
	daysRaw := getDefault(l, "CLOUDIF_ACCESS_PUSH_DAYS", strconv.Itoa(DefaultPushDays))
	days, err := ParseDays(daysRaw)
	if err != nil {
		return Push{}, fmt.Errorf("CLOUDIF_ACCESS_PUSH_DAYS invalido: %q", daysRaw)
	}
	cfg.Days = days
	if _, err := url.ParseRequestURI(cfg.URL); err != nil {
		return Push{}, fmt.Errorf("CLOUDIF_ACCESS_INGEST_URL invalido: %w", err)
	}
	return cfg, nil
}

// ParseDays mirrors Python's max(1, min(int(raw), 90)). int() accepts
// surrounding whitespace, an optional sign and underscores between digits;
// big.Int keeps huge values from failing where Python would clamp them.
func ParseDays(raw string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("vazio")
	}
	// Python int() allows underscores only between digits. Remove them after a
	// light validation; invalid placements still fail below.
	cleaned := strings.ReplaceAll(s, "_", "")
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") {
		return 0, errors.New("underscore invalido")
	}
	n, ok := new(big.Int).SetString(cleaned, 10)
	if !ok {
		return 0, fmt.Errorf("nao numerico: %q", raw)
	}
	if n.Cmp(big.NewInt(1)) < 0 {
		return 1, nil
	}
	if n.Cmp(big.NewInt(90)) > 0 {
		return 90, nil
	}
	return int(n.Int64()), nil
}

// NowUTC returns the canonical timestamp format used across the service.
func NowUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}
