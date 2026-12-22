package dockerops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFakeLifecycle(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	ctx := context.Background()

	res, err := f.Run(ctx, RunSpec{
		Name:           "cloudif-demo-web",
		Image:          "cloudif-demo-web:latest",
		Network:        "cloudif-publications",
		NetworkAliases: []string{"cloudif-p1-active-web"},
		RestartPolicy:  RestartUnlessStopped,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ID) != 64 || !reRunContainerID.MatchString(res.ID) {
		t.Fatalf("container id = %q", res.ID)
	}
	if res.Name != "cloudif-demo-web" {
		t.Errorf("name = %q", res.Name)
	}
	got, ok := f.Container("cloudif-demo-web")
	if !ok || got.ID != res.ID || !got.State.Running || got.State.Status != "running" {
		t.Fatalf("container after Run = %+v, ok=%v", got, ok)
	}
	net, ok := got.NetworkSettings.Networks["cloudif-publications"]
	if !ok || len(net.Aliases) != 1 || net.Aliases[0] != "cloudif-p1-active-web" {
		t.Errorf("networks = %+v", got.NetworkSettings.Networks)
	}

	insp, err := f.InspectContainer(ctx, "cloudif-demo-web")
	if err != nil || insp.ID != res.ID {
		t.Fatalf("InspectContainer = %+v, %v", insp, err)
	}
	// Docker IDs are not allowlisted in this policy, so an ID ref is rejected.
	callsBefore := len(f.Calls())
	if _, err := f.InspectContainer(ctx, res.ID); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("InspectContainer(id) = %v, want ErrNotAllowed", err)
	}
	if len(f.Calls()) != callsBefore {
		t.Errorf("rejected call was recorded")
	}

	if err := f.Stop(ctx, "cloudif-demo-web", 20); err != nil {
		t.Fatal(err)
	}
	got, _ = f.Container("cloudif-demo-web")
	if got.State.Running || got.State.Status != "exited" {
		t.Errorf("state after Stop = %+v", got.State)
	}
	if err := f.Start(ctx, "cloudif-demo-web"); err != nil {
		t.Fatal(err)
	}
	got, _ = f.Container("cloudif-demo-web")
	if !got.State.Running || got.State.Status != "running" {
		t.Errorf("state after Start = %+v", got.State)
	}
	if err := f.Restart(ctx, "cloudif-demo-web", 10); err != nil {
		t.Fatal(err)
	}
	got, _ = f.Container("cloudif-demo-web")
	if !got.State.Running || got.RestartCount != 1 {
		t.Errorf("state after Restart = %+v", got)
	}

	commitID, err := f.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif-demo-web:snap", NoPause: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reImageIDOut.MatchString(commitID) {
		t.Fatalf("commit id = %q", commitID)
	}
	img, err := f.InspectImage(ctx, "cloudif-demo-web:snap")
	if err != nil || img.ID != commitID || len(img.RepoTags) != 1 || img.RepoTags[0] != "cloudif-demo-web:snap" {
		t.Fatalf("image after Commit = %+v, %v", img, err)
	}

	contextDir := filepath.Join(env.buildRoot, "cloudif-demo")
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	buildID, err := f.Build(ctx, BuildSpec{
		Tag:        "cloudif-demo-web:built",
		ContextDir: contextDir,
		Labels:     map[string]string{"cloudif.project": "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	img, err = f.InspectImage(ctx, "cloudif-demo-web:built")
	if err != nil || img.ID != buildID || img.Config.Labels["cloudif.project"] != "demo" {
		t.Fatalf("image after Build = %+v, %v", img, err)
	}

	if err := f.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "cloudif-demo-web", Force: true}); err != nil {
		t.Fatal(err)
	}
	got, _ = f.Container("cloudif-demo-web")
	if _, exists := got.NetworkSettings.Networks["cloudif-publications"]; exists {
		t.Errorf("network still attached after disconnect")
	}
	if err := f.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "cloudif-demo-web"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("second disconnect = %v, want ErrNotFound", err)
	}
	if err := f.NetworkConnect(ctx, NetworkConnectSpec{
		Network:   "cloudif-publications",
		Container: "cloudif-demo-web",
		Aliases:   []string{"cloudif-p1-active-web"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.NetworkConnect(ctx, NetworkConnectSpec{Network: "cloudif-publications", Container: "cloudif-demo-web"}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate connect = %v, want ErrConflict", err)
	}

	if _, err := f.Run(ctx, RunSpec{Name: "cloudif-demo-web", Image: "cloudif-demo-web:latest"}); !errors.Is(err, ErrConflict) {
		t.Errorf("duplicate Run = %v, want ErrConflict", err)
	}
	if err := f.Remove(ctx, "cloudif-demo-web", RemoveOptions{}); !errors.Is(err, ErrConflict) {
		t.Errorf("Remove running = %v, want ErrConflict", err)
	}
	if err := f.Remove(ctx, "cloudif-demo-web", RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Container("cloudif-demo-web"); ok {
		t.Errorf("container still present after Remove")
	}
	if _, err := f.InspectContainer(ctx, "cloudif-demo-web"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Inspect after Remove = %v, want ErrNotFound", err)
	}

	calls := f.Calls()
	if len(calls) == 0 {
		t.Fatal("no calls recorded")
	}
	if calls[0].Op != OpRun {
		t.Errorf("first call = %q", calls[0].Op)
	}
	assertArgs(t, calls[0].Argv, []string{
		"docker", "run", "--detach", "--name", "cloudif-demo-web",
		"--restart", "unless-stopped",
		"--network", "cloudif-publications",
		"--network-alias", "cloudif-p1-active-web",
		"cloudif-demo-web:latest",
	})
}

func TestFakeSeedAndNotFound(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	ctx := context.Background()

	f.SeedContainer(ContainerInspect{
		ID:    testContainerID,
		Name:  "cloudif-demo-web",
		State: ContainerState{Status: "running", Running: true},
	})
	f.SeedImage(ImageInspect{
		ID:       "sha256:" + testImageIDHex,
		RepoTags: []string{"cloudif/demo-web:runtime"},
		Config:   ImageConfig{Labels: map[string]string{"cloudif.project": "demo"}},
	})

	got, err := f.InspectContainer(ctx, testContainerID[:12])
	if err != nil || got.ID != testContainerID {
		t.Fatalf("InspectContainer by id prefix = %+v, %v", got, err)
	}
	if err := f.Start(ctx, testContainerID[:12]); err != nil {
		t.Errorf("Start by id prefix: %v", err)
	}
	if img, err := f.InspectImage(ctx, "sha256:"+testImageIDHex[:12]); err != nil || img.ID != "sha256:"+testImageIDHex {
		t.Errorf("InspectImage by id prefix = %+v, %v", img, err)
	}
	if img, err := f.InspectImage(ctx, "cloudif/demo-web:runtime"); err != nil || img.Config.Labels["cloudif.project"] != "demo" {
		t.Errorf("InspectImage by tag = %+v, %v", img, err)
	}
	// Untagged reference resolves implicit :latest only if that tag exists.
	f.SeedImage(ImageInspect{ID: "sha256:" + strings.Repeat("9", 64), RepoTags: []string{"cloudif-other:latest"}})
	if img, err := f.InspectImage(ctx, "cloudif-other"); err != nil || img.RepoTags[0] != "cloudif-other:latest" {
		t.Errorf("InspectImage implicit latest = %+v, %v", img, err)
	}

	// Seeded but non-allowlisted containers are still rejected.
	f.SeedContainer(ContainerInspect{ID: strings.Repeat("7", 64), Name: "komodo"})
	if _, err := f.InspectContainer(ctx, "komodo"); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("seeded foreign container = %v, want ErrNotAllowed", err)
	}
	if _, err := f.InspectContainer(ctx, "cloudif-missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing container = %v, want ErrNotFound", err)
	}
	if _, err := f.InspectImage(ctx, "cloudif/missing:1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing image = %v, want ErrNotFound", err)
	}
	if err := f.Start(ctx, "cloudif-missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Start missing = %v, want ErrNotFound", err)
	}
	if err := f.Stop(ctx, "cloudif-missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stop missing = %v, want ErrNotFound", err)
	}
	if err := f.Restart(ctx, "cloudif-missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("Restart missing = %v, want ErrNotFound", err)
	}
	if err := f.Remove(ctx, "cloudif-missing", RemoveOptions{Force: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Remove missing = %v, want ErrNotFound", err)
	}
	if _, err := f.Commit(ctx, CommitSpec{Container: "cloudif-missing", Image: "cloudif/missing:1"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Commit missing = %v, want ErrNotFound", err)
	}
	if err := f.NetworkConnect(ctx, NetworkConnectSpec{Network: "cloudif-publications", Container: "cloudif-missing"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("NetworkConnect missing = %v, want ErrNotFound", err)
	}
	if err := f.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "cloudif-missing"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("NetworkDisconnect missing = %v, want ErrNotFound", err)
	}
}

func TestFakeValidationParityWithHost(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cases := []struct {
		name string
		want error
		host func(*HostOps) error
		fake func(*Fake) error
	}{
		{
			"inspect foreign container",
			ErrNotAllowed,
			func(h *HostOps) error { _, err := h.InspectContainer(ctx, "komodo"); return err },
			func(f *Fake) error { _, err := f.InspectContainer(ctx, "komodo"); return err },
		},
		{
			"inspect invalid container",
			ErrInvalid,
			func(h *HostOps) error { _, err := h.InspectContainer(ctx, "bad name"); return err },
			func(f *Fake) error { _, err := f.InspectContainer(ctx, "bad name"); return err },
		},
		{
			"inspect foreign image",
			ErrNotAllowed,
			func(h *HostOps) error { _, err := h.InspectImage(ctx, "ubuntu:22.04"); return err },
			func(f *Fake) error { _, err := f.InspectImage(ctx, "ubuntu:22.04"); return err },
		},
		{
			"start foreign",
			ErrNotAllowed,
			func(h *HostOps) error { return h.Start(ctx, "komodo") },
			func(f *Fake) error { return f.Start(ctx, "komodo") },
		},
		{
			"stop negative grace",
			ErrInvalid,
			func(h *HostOps) error { return h.Stop(ctx, "cloudif-demo-web", -1) },
			func(f *Fake) error { return f.Stop(ctx, "cloudif-demo-web", -1) },
		},
		{
			"restart grace too large",
			ErrInvalid,
			func(h *HostOps) error { return h.Restart(ctx, "cloudif-demo-web", MaxGraceSeconds+1) },
			func(f *Fake) error { return f.Restart(ctx, "cloudif-demo-web", MaxGraceSeconds+1) },
		},
		{
			"remove foreign",
			ErrNotAllowed,
			func(h *HostOps) error { return h.Remove(ctx, "komodo", RemoveOptions{}) },
			func(f *Fake) error { return f.Remove(ctx, "komodo", RemoveOptions{}) },
		},
		{
			"commit foreign container",
			ErrNotAllowed,
			func(h *HostOps) error {
				_, err := h.Commit(ctx, CommitSpec{Container: "komodo", Image: "cloudif-demo-web:snap"})
				return err
			},
			func(f *Fake) error {
				_, err := f.Commit(ctx, CommitSpec{Container: "komodo", Image: "cloudif-demo-web:snap"})
				return err
			},
		},
		{
			"commit target without tag",
			ErrInvalid,
			func(h *HostOps) error {
				_, err := h.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif-demo-web"})
				return err
			},
			func(f *Fake) error {
				_, err := f.Commit(ctx, CommitSpec{Container: "cloudif-demo-web", Image: "cloudif-demo-web"})
				return err
			},
		},
		{
			"build relative context",
			ErrInvalid,
			func(h *HostOps) error {
				_, err := h.Build(ctx, BuildSpec{Tag: "cloudif-demo-web:snap", ContextDir: "relative"})
				return err
			},
			func(f *Fake) error {
				_, err := f.Build(ctx, BuildSpec{Tag: "cloudif-demo-web:snap", ContextDir: "relative"})
				return err
			},
		},
		{
			"network connect foreign network",
			ErrNotAllowed,
			func(h *HostOps) error {
				return h.NetworkConnect(ctx, NetworkConnectSpec{Network: "bridge", Container: "cloudif-demo-web"})
			},
			func(f *Fake) error {
				return f.NetworkConnect(ctx, NetworkConnectSpec{Network: "bridge", Container: "cloudif-demo-web"})
			},
		},
		{
			"network disconnect foreign container",
			ErrNotAllowed,
			func(h *HostOps) error {
				return h.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "komodo"})
			},
			func(f *Fake) error {
				return f.NetworkDisconnect(ctx, NetworkDisconnectSpec{Network: "cloudif-publications", Container: "komodo"})
			},
		},
		{
			"run foreign name",
			ErrNotAllowed,
			func(h *HostOps) error {
				_, err := h.Run(ctx, RunSpec{Name: "komodo", Image: "cloudif-demo-web:latest"})
				return err
			},
			func(f *Fake) error {
				_, err := f.Run(ctx, RunSpec{Name: "komodo", Image: "cloudif-demo-web:latest"})
				return err
			},
		},
		{
			"run env key with value",
			ErrInvalid,
			func(h *HostOps) error {
				_, err := h.Run(ctx, RunSpec{Name: "cloudif-demo-web", Image: "cloudif-demo-web:latest", EnvKeys: []string{"A=B"}})
				return err
			},
			func(f *Fake) error {
				_, err := f.Run(ctx, RunSpec{Name: "cloudif-demo-web", Image: "cloudif-demo-web:latest", EnvKeys: []string{"A=B"}})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, stub := newHostForTest(t, env, nil)
			fake := NewFake(env.policy)
			if err := tc.host(host); !errors.Is(err, tc.want) {
				t.Errorf("HostOps error = %v, want %v", err, tc.want)
			}
			if err := tc.fake(fake); !errors.Is(err, tc.want) {
				t.Errorf("Fake error = %v, want %v", err, tc.want)
			}
			if len(stub.snapshot()) != 0 {
				t.Errorf("HostOps runner was called for rejected input")
			}
			if len(fake.Calls()) != 0 {
				t.Errorf("Fake recorded a call for rejected input")
			}
		})
	}
}

func TestFakeErrorInjection(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	ctx := context.Background()
	f.SeedContainer(ContainerInspect{
		ID:    testContainerID,
		Name:  "/cloudif-demo-web",
		State: ContainerState{Status: "running", Running: true},
	})
	boom := errors.New("boom")
	f.SetError(OpStop, boom)
	if err := f.Stop(ctx, "cloudif-demo-web", 5); !errors.Is(err, boom) {
		t.Fatalf("Stop error = %v, want boom", err)
	}
	got, _ := f.Container("cloudif-demo-web")
	if !got.State.Running {
		t.Errorf("state changed despite injected failure")
	}
	if len(f.Calls()) != 1 {
		t.Errorf("calls = %d, want 1", len(f.Calls()))
	}
	f.SetError(OpStop, nil)
	if err := f.Stop(ctx, "cloudif-demo-web", 5); err != nil {
		t.Fatal(err)
	}
	got, _ = f.Container("cloudif-demo-web")
	if got.State.Running {
		t.Errorf("state not updated after clearing failure")
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Errorf("SetError with unknown op did not panic")
			}
		}()
		f.SetError("NotAnOp", boom)
	}()
}

func TestFakeCopiesAreIsolated(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	f.SeedContainer(ContainerInspect{
		ID:   testContainerID,
		Name: "/cloudif-demo-web",
		State: ContainerState{
			Status:  "running",
			Running: true,
			Health:  &HealthState{Status: "healthy"},
		},
		Config: ContainerConfig{Labels: map[string]string{"cloudif.project": "demo"}},
		NetworkSettings: ContainerNetworkSettings{
			Networks: map[string]ContainerNetwork{
				"cloudif-publications": {Aliases: []string{"cloudif-p1-active-web"}},
			},
		},
		Mounts: []Mount{{Type: "bind", Source: "/etc/komodo/stacks/cloudif-demo", Destination: "/var/www/html"}},
	})
	f.SeedImage(ImageInspect{
		ID:       "sha256:" + testImageIDHex,
		RepoTags: []string{"cloudif/demo-web:runtime"},
		Config:   ImageConfig{Labels: map[string]string{"cloudif.project": "demo"}},
	})

	c, ok := f.Container("cloudif-demo-web")
	if !ok {
		t.Fatal("seeded container missing")
	}
	c.Config.Labels["cloudif.project"] = "mutated"
	c.State.Health.Status = "mutated"
	c.NetworkSettings.Networks["cloudif-publications"].Aliases[0] = "mutated"
	c.NetworkSettings.Networks["other"] = ContainerNetwork{}
	c.Mounts[0].Destination = "/mutated"

	again, _ := f.Container("cloudif-demo-web")
	if again.Config.Labels["cloudif.project"] != "demo" || again.State.Health.Status != "healthy" {
		t.Errorf("container state mutated through returned copy: %+v", again)
	}
	if _, exists := again.NetworkSettings.Networks["other"]; exists {
		t.Errorf("networks map mutated through returned copy")
	}
	if again.NetworkSettings.Networks["cloudif-publications"].Aliases[0] != "cloudif-p1-active-web" {
		t.Errorf("aliases mutated through returned copy")
	}
	if again.Mounts[0].Destination != "/var/www/html" {
		t.Errorf("mounts mutated through returned copy")
	}

	// Mutating an InspectContainer result must not leak either.
	insp, err := f.InspectContainer(context.Background(), "cloudif-demo-web")
	if err != nil {
		t.Fatal(err)
	}
	insp.Config.Labels["cloudif.project"] = "mutated"
	insp.Config.Cmd = append(insp.Config.Cmd, "x")
	again, _ = f.Container("cloudif-demo-web")
	if again.Config.Labels["cloudif.project"] != "demo" || len(again.Config.Cmd) != 0 {
		t.Errorf("InspectContainer result mutated fake state: %+v", again.Config)
	}

	img, ok := f.Image("cloudif/demo-web:runtime")
	if !ok {
		t.Fatal("seeded image missing")
	}
	img.Config.Labels["cloudif.project"] = "mutated"
	img.RepoTags[0] = "mutated"
	imgAgain, _ := f.Image("cloudif/demo-web:runtime")
	if imgAgain.Config.Labels["cloudif.project"] != "demo" || imgAgain.RepoTags[0] != "cloudif/demo-web:runtime" {
		t.Errorf("image state mutated through returned copy: %+v", imgAgain)
	}

	// Calls() returns a copy of the recorded argv.
	calls := f.Calls()
	calls[0].Argv[0] = "mutated"
	if len(f.Calls()[0].Argv) == 0 || f.Calls()[0].Argv[0] == "mutated" {
		t.Errorf("calls slice is not isolated")
	}
}

func TestFakeContextCanceledAndReset(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	f.SeedContainer(ContainerInspect{ID: testContainerID, Name: "/cloudif-demo-web", State: ContainerState{Status: "running", Running: true}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.Start(ctx, "cloudif-demo-web"); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Start = %v, want context.Canceled", err)
	}
	if len(f.Calls()) != 0 {
		t.Errorf("canceled call was recorded")
	}
	if err := f.Start(context.Background(), "cloudif-demo-web"); err != nil {
		t.Fatal(err)
	}
	f.Reset()
	if len(f.Calls()) != 0 {
		t.Errorf("calls not cleared by Reset")
	}
	if _, ok := f.Container("cloudif-demo-web"); ok {
		t.Errorf("containers not cleared by Reset")
	}
}

func TestFakeRetagMovesTag(t *testing.T) {
	env := newTestEnv(t)
	f := NewFake(env.policy)
	contextDir := filepath.Join(env.buildRoot, "cloudif-demo")
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := f.Build(ctx, BuildSpec{Tag: "cloudif-demo-web:base", ContextDir: contextDir})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.Build(ctx, BuildSpec{Tag: "cloudif-demo-web:base", ContextDir: contextDir})
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("build ids are equal: %q", first)
	}
	img, err := f.InspectImage(ctx, "cloudif-demo-web:base")
	if err != nil || img.ID != second {
		t.Fatalf("Image(tag) = %+v, %v; want %s", img, err, second)
	}
	old, ok := f.Image(first)
	if !ok {
		t.Fatalf("old image %s missing", first)
	}
	if len(old.RepoTags) != 0 {
		t.Errorf("old image still owns the tag: %+v", old.RepoTags)
	}

	// Two builds plus the InspectImage lookup.
	calls := f.Calls()
	if len(calls) != 3 {
		t.Errorf("calls = %d, want 3", len(calls))
	}
	if calls[0].Op != OpBuild || calls[1].Op != OpBuild {
		t.Errorf("first ops = %q, %q", calls[0].Op, calls[1].Op)
	}
	assertArgs(t, calls[0].Argv, []string{
		"docker", "build", "--quiet", "--pull=false",
		"--tag", "cloudif-demo-web:base",
		"--file", resolvePath(t, filepath.Join(contextDir, "Dockerfile")),
		resolvePath(t, contextDir),
	})
}
