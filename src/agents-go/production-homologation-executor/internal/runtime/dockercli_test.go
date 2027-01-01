package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"cloudiff.dev/agents/production-homologation-executor/internal/domain"
)

type scriptedRunner struct {
	outputs map[string][]byte
	err     error
	calls   [][]string
}

func (r *scriptedRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if r.err != nil {
		return nil, r.err
	}
	key := strings.Join(args, " ")
	if out, ok := r.outputs[key]; ok {
		return out, nil
	}
	return nil, errors.New("unexpected command: " + key)
}

func (r *scriptedRunner) Run(ctx context.Context, name string, args ...string) error {
	r.calls = append(r.calls, append([]string{name}, args...))
	return r.err
}

func imageJSON(id, user string) []byte {
	return []byte(`[{"Id":"` + id + `","Config":{"User":"` + user + `"}}]`)
}

func TestProveImageAcceptsRootlessImage(t *testing.T) {
	const imageID = "sha256:" + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	runner := &scriptedRunner{outputs: map[string][]byte{
		"image inspect " + imageID: imageJSON("sha256:"+strings.Repeat("b", 64), "65532:65532"),
	}}
	client := NewDockerCLI(runner, Options{Network: domain.DefaultNetwork})
	proof, err := client.ProveImage(context.Background(), imageID)
	if err != nil {
		t.Fatalf("ProveImage: %v", err)
	}
	if proof.User != "65532:65532" || proof.ID != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("proof = %+v", proof)
	}
}

func TestProveImageRejectsRootUsers(t *testing.T) {
	for _, user := range []string{"", "0", "root", "root:root", "0:0"} {
		runner := &scriptedRunner{outputs: map[string][]byte{
			"image inspect sha256:" + strings.Repeat("a", 64): imageJSON("sha256:"+strings.Repeat("b", 64), user),
		}}
		client := NewDockerCLI(runner, Options{})
		_, err := client.ProveImage(context.Background(), "sha256:"+strings.Repeat("a", 64))
		v, ok := domain.AsValidation(err)
		if !ok || v.Code != domain.CodeImageNotRootless {
			t.Fatalf("user %q: err = %v, want image_not_rootless", user, err)
		}
	}
}

func TestProveImageValidationOrder(t *testing.T) {
	runner := &scriptedRunner{}
	client := NewDockerCLI(runner, Options{})

	_, err := client.ProveImage(context.Background(), "not-a-digest")
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodeInvalidImageID {
		t.Fatalf("err = %v, want invalid_image_id", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("docker was called for an invalid id: %v", runner.calls)
	}

	runner = &scriptedRunner{err: errors.New("No such image")}
	client = NewDockerCLI(runner, Options{})
	_, err = client.ProveImage(context.Background(), "sha256:"+strings.Repeat("a", 64))
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodeImageNotFound {
		t.Fatalf("err = %v, want image_not_found", err)
	}
}

func TestProveImageMalformedInspect(t *testing.T) {
	runner := &scriptedRunner{outputs: map[string][]byte{
		"image inspect sha256:" + strings.Repeat("a", 64): []byte(`[]`),
	}}
	client := NewDockerCLI(runner, Options{})
	_, err := client.ProveImage(context.Background(), "sha256:"+strings.Repeat("a", 64))
	if v, ok := domain.AsValidation(err); !ok || v.Code != domain.CodeImageNotFound {
		t.Fatalf("err = %v, want image_not_found", err)
	}
}

func TestCreateBuildsHardenedArgs(t *testing.T) {
	runner := &scriptedRunner{}
	client := NewDockerCLI(runner, Options{})
	spec := ContainerSpec{
		Name:    "cloudif-prod-h-abcdef012345",
		ImageID: "sha256:" + strings.Repeat("a", 64),
		User:    domain.ContainerUser,
		Tmpfs:   "/tmp:rw,noexec,nosuid,size=16m,mode=1777",
		Memory:  "128m",
		PIDs:    128,
		CapDrop: []string{"ALL"},
	}
	if err := client.Create(context.Background(), spec); err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := []string{
		"docker", "create",
		"--name", spec.Name,
		"--read-only",
		"--user", "65532:65532",
		"--tmpfs", spec.Tmpfs,
		"--memory", "128m",
		"--pids-limit", "128",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		spec.ImageID,
	}
	got := runner.calls[0]
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("create args\n got: %v\nwant: %v", got, want)
	}
}

func TestConnectArgs(t *testing.T) {
	runner := &scriptedRunner{}
	client := NewDockerCLI(runner, Options{})
	if err := client.Connect(context.Background(), "cloudif-publications", "c1", "cloudif-prod-homologation"); err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(context.Background(), "cloudif-publications", "c2", ""); err != nil {
		t.Fatal(err)
	}
	first := strings.Join(runner.calls[0], " ")
	if first != "docker network connect --alias cloudif-prod-homologation cloudif-publications c1" {
		t.Fatalf("alias connect = %q", first)
	}
	second := strings.Join(runner.calls[1], " ")
	if second != "docker network connect cloudif-publications c2" {
		t.Fatalf("plain connect = %q", second)
	}
}

func TestRunningParsesState(t *testing.T) {
	runner := &scriptedRunner{outputs: map[string][]byte{
		"inspect -f {{.State.Running}} up":   []byte("true\n"),
		"inspect -f {{.State.Running}} down": []byte("false\n"),
	}}
	client := NewDockerCLI(runner, Options{})
	up, err := client.Running(context.Background(), "up")
	if err != nil || !up {
		t.Fatalf("up = %v, %v", up, err)
	}
	down, err := client.Running(context.Background(), "down")
	if err != nil || down {
		t.Fatalf("down = %v, %v", down, err)
	}
}

func TestNetworksParsesInspect(t *testing.T) {
	runner := &scriptedRunner{outputs: map[string][]byte{
		"inspect -f {{json .NetworkSettings.Networks}} c1": []byte(`{"cloudif-publications":{"IPAddress":"10.62.91.9"},"bridge":{}}`),
	}}
	client := NewDockerCLI(runner, Options{Network: domain.DefaultNetwork})
	nets, err := client.Networks(context.Background(), "c1")
	if err != nil {
		t.Fatalf("Networks: %v", err)
	}
	if _, ok := nets["cloudif-publications"]; !ok {
		t.Fatalf("nets = %v", nets)
	}
	ip, err := client.Address(context.Background(), "c1")
	if err != nil || ip != "10.62.91.9" {
		t.Fatalf("Address = %q, %v", ip, err)
	}
}

func TestAddressMissingIsOperational(t *testing.T) {
	runner := &scriptedRunner{outputs: map[string][]byte{
		"inspect -f {{json .NetworkSettings.Networks}} c1": []byte(`{"bridge":{}}`),
	}}
	client := NewDockerCLI(runner, Options{Network: domain.DefaultNetwork})
	_, err := client.Address(context.Background(), "c1")
	op, ok := domain.AsOperational(err)
	if !ok || op.Code != domain.CodeCandidateIPMissing {
		t.Fatalf("err = %v, want candidate_ip_missing", err)
	}
}

func smokeClientFor(t *testing.T, handler http.HandlerFunc) (*Client, *scriptedRunner, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := splitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	runner := &scriptedRunner{outputs: map[string][]byte{
		"inspect -f {{json .NetworkSettings.Networks}} c1": []byte(`{"cloudif-publications":{"IPAddress":"127.0.0.1"}}`),
	}}
	client := NewDockerCLI(runner, Options{
		Network:      domain.DefaultNetwork,
		SmokePort:    port,
		SmokeTimeout: 2 * time.Second,
	})
	return client, runner, srv.URL
}

func splitHostPort(hostport string) (string, string, error) {
	i := strings.LastIndex(hostport, ":")
	if i < 0 {
		return hostport, "", errors.New("no port")
	}
	return hostport[:i], hostport[i+1:], nil
}

func TestSmokeDigestsHealthBody(t *testing.T) {
	client, _, _ := smokeClientFor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != domain.SmokePath {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = w.Write([]byte("healthy"))
	})
	proof, err := client.Smoke(context.Background(), "c1")
	if err != nil {
		t.Fatalf("Smoke: %v", err)
	}
	if proof.Status != 200 || proof.Size != len("healthy") {
		t.Fatalf("proof = %+v", proof)
	}
	if proof.SHA256 == "" || len(proof.SHA256) != 64 {
		t.Fatalf("sha256 = %q", proof.SHA256)
	}
}

func TestSmokeRejectsNon200(t *testing.T) {
	client, _, _ := smokeClientFor(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err := client.Smoke(context.Background(), "c1")
	if _, ok := domain.AsOperational(err); !ok {
		t.Fatalf("err = %v, want operational", err)
	}
}

func TestPingUsesServerVersion(t *testing.T) {
	runner := &scriptedRunner{outputs: map[string][]byte{
		"version --format {{.Server.Version}}": []byte("29.5.2"),
	}}
	var ops []string
	client := NewDockerCLI(runner, Options{OnOp: func(op string, ok bool) {
		ops = append(ops, op)
	}})
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(ops) != 1 || ops[0] != "version" {
		t.Fatalf("ops = %v", ops)
	}
}
