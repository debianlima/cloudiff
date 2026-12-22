package docker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCreateArgsCarryHardeningAndLabels(t *testing.T) {
	spec := CreateSpec{
		Name:         "c",
		Image:        "sha256:" + strings.Repeat("a", 64),
		User:         "65532:65532",
		ReadOnly:     true,
		Tmpfs:        []string{"/tmp:rw,noexec,nosuid,size=16m,mode=1777"},
		Memory:       "192m",
		PidsLimit:    160,
		CapDrop:      []string{"ALL"},
		SecurityOpts: []string{"no-new-privileges"},
		Labels:       map[string]string{"b": "2", "a": "1"},
	}
	want := []string{
		"create", "--name", "c",
		"--read-only",
		"--user", "65532:65532",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=16m,mode=1777",
		"--memory", "192m",
		"--pids-limit", "160",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--label", "a=1",
		"--label", "b=2",
		spec.Image,
	}
	if got := createArgs(spec); !reflect.DeepEqual(got, want) {
		t.Fatalf("createArgs mismatch\n got: %#v\nwant: %#v", got, want)
	}
}

func TestConnectArgsAlias(t *testing.T) {
	if got, want := connectArgs("net", "c", nil), []string{"network", "connect", "net", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got, want := connectArgs("net", "c", []string{"active"}), []string{"network", "connect", "--alias", "active", "net", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestParseInspectPayload(t *testing.T) {
	raw := []byte(`[{
		"Id":"abc",
		"Name":"/cloudif-prod-public-x",
		"Image":"sha256:img",
		"State":{"Status":"running","Running":true},
		"Config":{"Image":"repo/img:tag","Labels":{"cloudif.project":"p"}},
		"NetworkSettings":{"Networks":{"cloudif-publications":{"IPAddress":"172.23.0.9","Aliases":["cloudif-prod-public-x","cloudif-production-active"]}}}
	}]`)
	got, err := parseInspectPayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("len = %d", len(got))
	}
	c := got[0]
	if c.Name != "cloudif-prod-public-x" || !c.Running || c.State != "running" {
		t.Fatalf("unexpected container: %+v", c)
	}
	if c.Labels["cloudif.project"] != "p" {
		t.Fatalf("labels: %+v", c.Labels)
	}
	ep := c.Endpoints["cloudif-publications"]
	if !ep.Connected || ep.IPAddress != "172.23.0.9" || len(ep.Aliases) != 2 {
		t.Fatalf("endpoint: %+v", ep)
	}
}

func TestIsTransientClassifiesDaemonFailures(t *testing.T) {
	if !isTransient(&CommandError{Err: errors.New("exit"), Stderr: "Cannot connect to the Docker daemon at unix:///var/run/docker.sock"}) {
		t.Fatal("daemon connection failure should be retryable")
	}
	if !isTransient(&CommandError{Err: context.DeadlineExceeded, TimedOut: true}) {
		t.Fatal("timeout should be retryable")
	}
	if isTransient(&CommandError{Err: errors.New("exit"), Stderr: "Error: No such image: sha256:x"}) {
		t.Fatal("missing image must not be retried")
	}
	if isTransient(context.Canceled) {
		t.Fatal("cancellation must not be retried")
	}
}

func TestCommandErrorRedactsNothingButKeepsStderrBounded(t *testing.T) {
	long := strings.Repeat("x", 2000)
	err := &CommandError{Args: []string{"inspect", "c"}, Err: errors.New("exit"), Stderr: long}
	msg := err.Error()
	if len(msg) > 800 {
		t.Fatalf("message too long: %d", len(msg))
	}
	if !strings.Contains(msg, "docker inspect c") {
		t.Fatalf("message missing command: %s", msg)
	}
}

func TestCLITimeout(t *testing.T) {
	if NewCLI("", 0).Bin != "docker" {
		t.Fatal("empty bin should default to docker")
	}
	if NewCLI("docker", time.Second).Timeout != time.Second {
		t.Fatal("timeout not retained")
	}
}
