package preview_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"cloudiff.local/agents/multiservice-preview-executor/internal/engine/enginetest"
	"cloudiff.local/agents/multiservice-preview-executor/internal/preview"
	"cloudiff.local/agents/multiservice-preview-executor/internal/state"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// The host release (u47) accepts these keys; this build does not implement
// them, so they must be detectable on every payload shape the broker may send.
func TestUnsupportedExtensionsDetectsHostReleaseFields(t *testing.T) {
	payload := validPayload()
	payload["runtime_variables"] = map[string]any{"API_URL": "http://api:3000"}
	payload["generated_secrets"] = []any{"SESSION_KEY"}
	payload["dependencies"] = []any{"mongo"}
	payload["mongodb"] = map[string]any{"database": "app"}
	applications := payload["applications"].([]any)
	applications[0].(map[string]any)["env_file"] = "/run/cloudiff/web.env"
	applications[0].(map[string]any)["mongo"] = map[string]any{"database": "app"}
	applications[1].(map[string]any)["runtime_variables"] = map[string]any{"X": "y"}

	got := preview.UnsupportedExtensions(payload)
	want := []string{
		"applications[].env_file",
		"applications[].mongo",
		"applications[].runtime_variables",
		"dependencies",
		"generated_secrets",
		"mongodb",
		"runtime_variables",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected extension fields:\n got %v\nwant %v", got, want)
	}
}

func TestUnsupportedExtensionsIsSilentForLegacyPayload(t *testing.T) {
	if got := preview.UnsupportedExtensions(validPayload()); got != nil {
		t.Fatalf("legacy payload must not be flagged: %v", got)
	}
	if got := preview.UnsupportedExtensions([]any{1, 2}); got != nil {
		t.Fatalf("non-object payload must not be flagged: %v", got)
	}
}

func TestStrictPayloadRejectsExtensionsBeforeSideEffects(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout:  time.Second,
		Probe:         okProbe,
		Logger:        discardLogger(),
		StrictPayload: true,
	})
	payload := validPayload()
	registerValidImages(fake, payload)
	payload["runtime_variables"] = map[string]any{"API_URL": "http://api:3000"}

	_, err := service.Create(context.Background(), payload)
	contractErr := requireContractError(t, err, "unsupported_contract_field", 422)
	detail, ok := contractErr.Detail.(map[string]any)
	if !ok {
		t.Fatalf("detail is not an object: %#v", contractErr.Detail)
	}
	fields, ok := detail["fields"].([]string)
	if !ok || len(fields) != 1 || fields[0] != "runtime_variables" {
		t.Fatalf("unexpected detail.fields: %#v", detail["fields"])
	}
	if created := fake.NetworksCreated(); len(created) != 0 {
		t.Fatalf("strict mode created a network: %v", created)
	}
	if specs := fake.Specs(); len(specs) != 0 {
		t.Fatalf("strict mode created containers: %d", len(specs))
	}
	if _, found, _ := store.Get(context.Background(), payloadPreviewID(payload)); found {
		t.Fatalf("strict mode persisted a preview row")
	}
	if !strings.Contains(contractErr.Message, "extensões") {
		t.Fatalf("unexpected message: %q", contractErr.Message)
	}
}

// Default (legacy) behaviour: unknown keys are ignored, but the operator sees
// which extensions the broker is already sending.
func TestLenientPayloadReportsExtensionsAndCreates(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	var seen []string
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout: time.Second,
		Probe:        okProbe,
		Logger:       discardLogger(),
		OnUnsupportedExtensions: func(fields []string) {
			seen = append(seen, fields...)
		},
	})
	payload := validPayload()
	registerValidImages(fake, payload)
	payload["generated_secrets"] = []any{"SESSION_KEY"}

	result, err := service.Create(context.Background(), payload)
	if err != nil {
		t.Fatalf("lenient create failed: %v", err)
	}
	if result["status"] != "running" {
		t.Fatalf("unexpected status: %#v", result["status"])
	}
	if len(seen) != 1 || seen[0] != "generated_secrets" {
		t.Fatalf("extension hook not called with the drifted field: %v", seen)
	}
	if result["secrets_included"] != false {
		t.Fatalf("payload claimed secrets that this build never generates: %#v", result["secrets_included"])
	}
}

// Strict mode must not change anything for a legacy payload.
func TestStrictPayloadAcceptsLegacyPayload(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout:  time.Second,
		Probe:         okProbe,
		Logger:        discardLogger(),
		StrictPayload: true,
	})
	payload := validPayload()
	registerValidImages(fake, payload)

	if _, err := service.Create(context.Background(), payload); err != nil {
		t.Fatalf("strict mode rejected a legacy payload: %v", err)
	}
	if len(fake.NetworksCreated()) != 1 {
		t.Fatalf("expected one network, got %v", fake.NetworksCreated())
	}
}

// Contract drift is detected before payload validation: a broker that sends a
// u47 extension while another field is missing or invalid must still be refused
// loudly in strict mode. Otherwise a renamed or removed required field would
// mask the extension from the cutover gate.
func TestStrictPayloadRejectsExtensionsBeforePayloadValidation(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout:  time.Second,
		Probe:         okProbe,
		Logger:        discardLogger(),
		StrictPayload: true,
	})
	payload := validPayload()
	payload["runtime_variables"] = map[string]any{"API_URL": "http://api:3000"}
	delete(payload, "ttl_seconds") // would be 400 required_field_missing

	_, err := service.Create(context.Background(), payload)
	contractErr := requireContractError(t, err, "unsupported_contract_field", 422)
	detail, ok := contractErr.Detail.(map[string]any)
	if !ok {
		t.Fatalf("detail is not an object: %#v", contractErr.Detail)
	}
	fields, ok := detail["fields"].([]string)
	if !ok || len(fields) != 1 || fields[0] != "runtime_variables" {
		t.Fatalf("unexpected detail.fields: %#v", detail["fields"])
	}
	if len(fake.NetworksCreated()) != 0 || len(fake.Specs()) != 0 {
		t.Fatalf("strict refusal had side effects: networks=%v specs=%d", fake.NetworksCreated(), len(fake.Specs()))
	}
	if _, found, _ := store.Get(context.Background(), payloadPreviewID(payload)); found {
		t.Fatal("strict refusal persisted a preview row")
	}
}

// Default mode must keep the legacy wire answer for an invalid payload, but the
// drift is still reported so the operator sees the broker already sending it.
func TestLenientPayloadCountsExtensionsEvenWhenPayloadIsInvalid(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	var seen []string
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout: time.Second,
		Probe:        okProbe,
		Logger:       discardLogger(),
		OnUnsupportedExtensions: func(fields []string) {
			seen = append(seen, fields...)
		},
	})
	payload := validPayload()
	payload["generated_secrets"] = []any{"SESSION_KEY"}
	payload["ttl_seconds"] = 10 // invalid TTL: legacy returns 400 invalid_ttl

	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "invalid_ttl", 400)
	if len(seen) != 1 || seen[0] != "generated_secrets" {
		t.Fatalf("drift not counted for an invalid drifted payload: %v", seen)
	}
	if len(fake.NetworksCreated()) != 0 {
		t.Fatalf("invalid payload created a network: %v", fake.NetworksCreated())
	}
}

// A refused payload is logged with preview_id only when it matches the frozen
// grammar; arbitrary input must never reach the log.
func TestStrictPayloadLogsOnlyAValidPreviewID(t *testing.T) {
	fake := enginetest.New()
	store := state.NewMemory()
	var logged []map[string]any
	service := preview.New(fake, store, preview.Options{
		ProbeTimeout:  time.Second,
		Probe:         okProbe,
		Logger:        slog.New(slog.NewJSONHandler(&captureWriter{records: &logged}, nil)),
		StrictPayload: true,
	})
	payload := validPayload()
	payload["runtime_variables"] = map[string]any{"API_URL": "http://api:3000"}
	payload["preview_id"] = "pv_do-not-echo-this"

	_, err := service.Create(context.Background(), payload)
	requireContractError(t, err, "unsupported_contract_field", 422)
	for _, record := range logged {
		if record["msg"] != "preview payload uses unsupported contract extensions" {
			continue
		}
		if value, present := record["preview_id"]; present && value != "" {
			t.Fatalf("invalid preview_id was logged: %#v", value)
		}
		return
	}
	t.Fatal("strict refusal was not logged")
}

type captureWriter struct {
	mu      sync.Mutex
	records *[]map[string]any
}

func (w *captureWriter) Write(p []byte) (int, error) {
	var record map[string]any
	if err := json.Unmarshal(p, &record); err != nil {
		return 0, err
	}
	w.mu.Lock()
	*w.records = append(*w.records, record)
	w.mu.Unlock()
	return len(p), nil
}

func TestUnsupportedExtensionsAcceptsApplicationDescriptorsAsMaps(t *testing.T) {
	payload := validPayload()
	payload["applications"] = []map[string]any{
		{"service": "web", "env_file": "/run/cloudiff/web.env"},
	}
	got := preview.UnsupportedExtensions(payload)
	if len(got) != 1 || got[0] != "applications[].env_file" {
		t.Fatalf("unexpected extensions for []map applications: %v", got)
	}
}

// Presence is the drift signal even when the value is null/empty: a broker
// that sends the key is using the host-release contract.
func TestUnsupportedExtensionsReportsNullValuesByPresence(t *testing.T) {
	payload := validPayload()
	payload["workspace_bridges"] = nil
	payload["applications"].([]any)[0].(map[string]any)["secrets"] = nil
	got := preview.UnsupportedExtensions(payload)
	want := "applications[].secrets,workspace_bridges"
	if strings.Join(got, ",") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}

// POST /v1/workspace-bridges is implemented by this build (bridge.go and
// server.go), so no host-release-only route is documented any more. The
// detector stays in place for the next u47-only route and must never attribute
// a lookalike path.
func TestUnsupportedRouteHasNoHostOnlyRoutesLeft(t *testing.T) {
	for _, path := range []string{
		"/v1/workspace-bridges",
		"/v1/workspace-bridges/",
		"/v1/workspace-bridges/bridge-1",
		"/v1/workspace-bridgesx",
		"/v1/workspace-bridge",
		"/v1/previews",
		"",
	} {
		if route, ok := preview.UnsupportedRoute(path); ok || route != "" {
			t.Fatalf("UnsupportedRoute(%q) = %q,%v; want no host-only route", path, route, ok)
		}
	}
}
