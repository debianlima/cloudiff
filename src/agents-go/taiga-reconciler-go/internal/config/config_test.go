package config

import (
	"errors"
	"os"
	"testing"
	"time"
)

var allEnv = []string{
	"TAIGA_RECONCILER_HOST",
	"TAIGA_RECONCILER_PORT",
	"TAIGA_RECONCILER_TOKEN",
	"TAIGA_BACK_CONTAINER",
	"TAIGA_RECONCILER_DOCKER",
	"TAIGA_RECONCILER_RECONCILE_TIMEOUT",
	"TAIGA_RECONCILER_GRANT_TIMEOUT",
	"TAIGA_RECONCILER_DELETE_TIMEOUT",
	"TAIGA_RECONCILER_SUMMARY_TIMEOUT",
	"TAIGA_RECONCILER_SHUTDOWN_TIMEOUT",
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range allEnv {
		if old, ok := os.LookupEnv(name); ok {
			t.Cleanup(func() { _ = os.Setenv(name, old) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(name) })
		}
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAIGA_RECONCILER_TOKEN", "tok")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Host:             "10.62.91.5",
		Port:             19010,
		Token:            "tok",
		Container:        "taiga-current-taiga-back-1",
		DockerBinary:     "docker",
		ReconcileTimeout: 120 * time.Second,
		GrantTimeout:     60 * time.Second,
		DeleteTimeout:    120 * time.Second,
		SummaryTimeout:   120 * time.Second,
		ShutdownTimeout:  10 * time.Second,
	}
	if cfg != want {
		t.Fatalf("cfg = %+v, want %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv(t)
	t.Setenv("TAIGA_RECONCILER_TOKEN", "secret")
	t.Setenv("TAIGA_RECONCILER_HOST", "")
	t.Setenv("TAIGA_RECONCILER_PORT", " 19100 ")
	t.Setenv("TAIGA_BACK_CONTAINER", "back-2")
	t.Setenv("TAIGA_RECONCILER_DOCKER", "/opt/bin/docker")
	t.Setenv("TAIGA_RECONCILER_RECONCILE_TIMEOUT", "1500ms")
	t.Setenv("TAIGA_RECONCILER_GRANT_TIMEOUT", "2s")
	t.Setenv("TAIGA_RECONCILER_DELETE_TIMEOUT", "3s")
	t.Setenv("TAIGA_RECONCILER_SUMMARY_TIMEOUT", "4s")
	t.Setenv("TAIGA_RECONCILER_SHUTDOWN_TIMEOUT", "5s")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Host != "" {
		t.Errorf("Host = %q, want empty (os.environ.get semantics)", cfg.Host)
	}
	if cfg.Port != 19100 || cfg.Container != "back-2" || cfg.DockerBinary != "/opt/bin/docker" {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.ReconcileTimeout != 1500*time.Millisecond || cfg.GrantTimeout != 2*time.Second ||
		cfg.DeleteTimeout != 3*time.Second || cfg.SummaryTimeout != 4*time.Second ||
		cfg.ShutdownTimeout != 5*time.Second {
		t.Errorf("timeouts = %+v", cfg)
	}
}

func TestLoadTokenRequired(t *testing.T) {
	clearEnv(t)
	if _, err := Load(); !errors.Is(err, ErrMissingToken) {
		t.Fatalf("unset token err = %v, want ErrMissingToken", err)
	}
	t.Setenv("TAIGA_RECONCILER_TOKEN", "")
	if _, err := Load(); !errors.Is(err, ErrMissingToken) {
		t.Fatalf("empty token err = %v, want ErrMissingToken", err)
	}
	t.Setenv("TAIGA_RECONCILER_TOKEN", " ")
	if cfg, err := Load(); err != nil || cfg.Token != " " {
		t.Fatalf("whitespace token should be accepted like Python truthiness: cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	cases := []struct{ name, value string }{
		{"TAIGA_RECONCILER_PORT", "abc"},
		{"TAIGA_RECONCILER_PORT", ""},
		{"TAIGA_RECONCILER_PORT", "19.5"},
		{"TAIGA_RECONCILER_GRANT_TIMEOUT", "zero"},
		{"TAIGA_RECONCILER_GRANT_TIMEOUT", "0s"},
		{"TAIGA_RECONCILER_GRANT_TIMEOUT", "-1s"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			clearEnv(t)
			t.Setenv("TAIGA_RECONCILER_TOKEN", "tok")
			t.Setenv(tc.name, tc.value)
			if _, err := Load(); err == nil {
				t.Fatalf("Load accepted %s=%q", tc.name, tc.value)
			}
		})
	}
}
