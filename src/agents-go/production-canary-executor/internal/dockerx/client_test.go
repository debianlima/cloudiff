package dockerx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
)

const imageID = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"

type recorded struct {
	Method string
	Path   string
	Query  string
	Body   string
}

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *[]recorded) {
	t.Helper()
	var calls []recorded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		calls = append(calls, recorded{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: string(raw)})
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	client, err := New("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client, &calls
}

func TestNewRejectsUnknownSchemes(t *testing.T) {
	for _, host := range []string{"npipe:////./pipe/docker_engine", "ssh://root@host", "unix://", "tcp://"} {
		if _, err := New(host); err == nil {
			t.Errorf("New(%q) accepted an unsupported host", host)
		}
	}
}

func TestImageInspect(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/"+imageID+"/json" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"Id":"` + imageID + `","Config":{"User":"65532:65532"}}`))
	})
	info, err := client.ImageInspect(context.Background(), imageID)
	if err != nil {
		t.Fatalf("ImageInspect: %v", err)
	}
	if info.ID != imageID || info.User != "65532:65532" {
		t.Fatalf("info = %+v", info)
	}
	if len(*calls) != 1 || (*calls)[0].Method != http.MethodGet {
		t.Fatalf("calls = %+v", *calls)
	}
}

func TestImageInspectNotFoundIsAPIError(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such image: nope"}`))
	})
	_, err := client.ImageInspect(context.Background(), imageID)
	if !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("err = %v, want engine.ErrNotFound", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Message != "No such image: nope" {
		t.Fatalf("apiErr = %#v", apiErr)
	}
}

func TestReadRetriesOn5xxAndThenSucceeds(t *testing.T) {
	var n int32
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		_, _ = w.Write([]byte(`{"Id":"` + imageID + `","Config":{"User":"65532"}}`))
	})
	if _, err := client.ImageInspect(context.Background(), imageID); err != nil {
		t.Fatalf("ImageInspect: %v", err)
	}
	if len(*calls) != 3 {
		t.Fatalf("calls = %d, want 3", len(*calls))
	}
}

func TestReadDoesNotRetryOn4xx(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad"}`))
	})
	if _, err := client.ImageInspect(context.Background(), imageID); err == nil {
		t.Fatal("expected error")
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(*calls))
	}
}

func TestMutationIsNotRetried(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	err := client.ContainerStart(context.Background(), "cloudif-prod-canary-ef01234567")
	if err == nil {
		t.Fatal("expected error")
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(*calls))
	}
}

func TestContainerInspectNetworks(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Id":"abc","Name":"/cloudif-prod-canary-x","State":{"Running":true},"NetworkSettings":{"Networks":{"cloudif-production-canary":{"IPAddress":"10.9.0.7"}}}}`))
	})
	info, err := client.ContainerInspect(context.Background(), "cloudif-prod-canary-x")
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	if info.Name != "cloudif-prod-canary-x" || !info.Running {
		t.Fatalf("info = %+v", info)
	}
	if info.Networks["cloudif-production-canary"].IPAddress != "10.9.0.7" {
		t.Fatalf("networks = %+v", info.Networks)
	}
}

func TestContainerCreatePayloadMatchesDockerCreateFlags(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/create" || r.URL.Query().Get("name") != "cloudif-prod-canary-ef01234567" {
			t.Errorf("request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"cid"}`))
	})
	_, err := client.ContainerCreate(context.Background(), engine.ContainerSpec{
		Name:        "cloudif-prod-canary-ef01234567",
		Image:       imageID,
		User:        "65532:65532",
		ReadOnly:    true,
		Tmpfs:       map[string]string{"/tmp": "rw,noexec,nosuid,size=16m,mode=1777"},
		MemoryBytes: 128 << 20,
		PidsLimit:   128,
		CapDrop:     []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges"},
		Labels:      map[string]string{"org.cloudiff.kind": "production-canary"},
	})
	if err != nil {
		t.Fatalf("ContainerCreate: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("calls = %d", len(*calls))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte((*calls)[0].Body), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body["Image"] != imageID || body["User"] != "65532:65532" {
		t.Fatalf("body = %v", body)
	}
	hc, ok := body["HostConfig"].(map[string]any)
	if !ok {
		t.Fatalf("HostConfig missing: %v", body)
	}
	checks := map[string]any{
		"ReadonlyRootfs": true,
		"Memory":         float64(128 << 20),
		"PidsLimit":      float64(128),
	}
	for k, want := range checks {
		if hc[k] != want {
			t.Errorf("HostConfig[%s] = %v, want %v", k, hc[k], want)
		}
	}
	if got := hc["CapDrop"].([]any); len(got) != 1 || got[0] != "ALL" {
		t.Errorf("CapDrop = %v", hc["CapDrop"])
	}
	if got := hc["SecurityOpt"].([]any); len(got) != 1 || got[0] != "no-new-privileges" {
		t.Errorf("SecurityOpt = %v", hc["SecurityOpt"])
	}
	tmpfs := hc["Tmpfs"].(map[string]any)
	if tmpfs["/tmp"] != "rw,noexec,nosuid,size=16m,mode=1777" {
		t.Errorf("Tmpfs = %v", tmpfs)
	}
}

func TestNetworkConnectCarriesAliasOnlyWhenAsked(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	ctx := context.Background()
	if err := client.NetworkConnect(ctx, "cloudif-production-canary", "c1", nil); err != nil {
		t.Fatal(err)
	}
	if err := client.NetworkConnect(ctx, "cloudif-production-canary", "c1", []string{"cloudif-prod-canary"}); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls = %d", len(*calls))
	}
	if (*calls)[0].Body != `{"Container":"c1"}` {
		t.Errorf("no-alias body = %s", (*calls)[0].Body)
	}
	if (*calls)[1].Path != "/networks/cloudif-production-canary/connect" {
		t.Errorf("path = %s", (*calls)[1].Path)
	}
	var withAlias map[string]any
	_ = json.Unmarshal([]byte((*calls)[1].Body), &withAlias)
	ep := withAlias["EndpointConfig"].(map[string]any)
	aliases := ep["Aliases"].([]any)
	if len(aliases) != 1 || aliases[0] != "cloudif-prod-canary" {
		t.Errorf("aliases = %v", aliases)
	}
}

func TestNetworkDisconnectBody(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	if err := client.NetworkDisconnect(context.Background(), "net", "c1"); err != nil {
		t.Fatal(err)
	}
	if (*calls)[0].Body != `{"Container":"c1","Force":false}` {
		t.Fatalf("body = %s", (*calls)[0].Body)
	}
}

func TestContainerRemoveForcesAndIgnoresMissing(t *testing.T) {
	client, calls := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container"}`))
	})
	if err := client.ContainerRemove(context.Background(), "gone", true); err != nil {
		t.Fatalf("ContainerRemove: %v", err)
	}
	if (*calls)[0].Query != "force=1" {
		t.Fatalf("query = %q", (*calls)[0].Query)
	}
}

func TestPingRespectsContextDeadline(t *testing.T) {
	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := client.Ping(ctx); err == nil {
		t.Fatal("Ping ignored the context deadline")
	}
}
