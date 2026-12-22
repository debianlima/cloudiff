package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContainerNameUsesLastTwelveCharacters(t *testing.T) {
	got := ContainerName("exe_0123456789abcdef01234567")
	want := "cloudif-prod-h-" + "cdef01234567"
	if got != want {
		t.Fatalf("ContainerName = %q, want %q", got, want)
	}
}

func TestPatterns(t *testing.T) {
	valid := []string{
		"exe_0123456789abcdef01234567",
		"rbk_0123456789abcdef01234567",
		"sha256:" + strings.Repeat("a", 64),
	}
	if !ExecutionIDPattern.MatchString(valid[0]) {
		t.Fatal("valid execution id rejected")
	}
	if !RollbackIDPattern.MatchString(valid[1]) {
		t.Fatal("valid rollback id rejected")
	}
	if !ImageIDPattern.MatchString(valid[2]) {
		t.Fatal("valid image id rejected")
	}

	invalidExec := []string{
		"exe_0123456789ABCDEF01234567", // uppercase
		"exe_0123456789abcdef0123456",  // short
		"rbk_0123456789abcdef01234567", // wrong prefix
	}
	for _, id := range invalidExec {
		if ExecutionIDPattern.MatchString(id) {
			t.Fatalf("execution id %q should be rejected", id)
		}
	}
	if RollbackIDPattern.MatchString("exe_0123456789abcdef01234567") {
		t.Fatal("deploy id accepted by rollback pattern")
	}
	if ImageIDPattern.MatchString("sha256:zz") {
		t.Fatal("malformed image id accepted")
	}
}

func TestStateAddCurrentHistory(t *testing.T) {
	st := NewState()
	if st.Current() != nil {
		t.Fatal("fresh state has a current release")
	}
	a := st.Add(Release{ExecutionID: "exe_a", Status: StatusActive, ProjectSlug: "p"})
	b := st.Add(Release{ExecutionID: "exe_b", Status: StatusActive, ProjectSlug: "p", PreviousReleaseID: &a.ID})
	if a.ID != 1 || b.ID != 2 {
		t.Fatalf("ids = %d,%d, want 1,2", a.ID, b.ID)
	}
	if string(a.Result) != "{}" {
		t.Fatalf("default result = %s, want {}", a.Result)
	}
	st.SetCurrent(b.ID)
	if got := st.Current(); got == nil || got.ID != b.ID {
		t.Fatalf("Current = %+v, want id %d", got, b.ID)
	}
	hist := st.History(1)
	if len(hist) != 1 || hist[0].ID != b.ID {
		t.Fatalf("History(1) = %+v, want newest release", hist)
	}
	if got := st.ByExecutionID("exe_a"); got == nil || got.ID != a.ID {
		t.Fatalf("ByExecutionID(exe_a) = %+v", got)
	}
	if got := st.ByExecutionID("exe_missing"); got != nil {
		t.Fatalf("ByExecutionID(missing) = %+v, want nil", got)
	}
	if err := st.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestStateAccessorsReturnCopies(t *testing.T) {
	st := NewState()
	rel := st.Add(Release{ExecutionID: "exe_a", Status: StatusActive})
	got := st.ByID(rel.ID)
	got.Status = "mutated"
	if st.Releases[0].Status != StatusActive {
		t.Fatal("State.ByID leaked a mutable pointer")
	}
}

func TestStateValidateRejectsInconsistencies(t *testing.T) {
	base := func() State {
		st := NewState()
		st.Add(Release{ExecutionID: "exe_a", Status: StatusActive})
		return st
	}

	t.Run("version", func(t *testing.T) {
		st := base()
		st.Version = 99
		if err := st.Validate(); err == nil {
			t.Fatal("expected version error")
		}
	})
	t.Run("duplicate id", func(t *testing.T) {
		st := base()
		st.Releases = append(st.Releases, st.Releases[0])
		if err := st.Validate(); err == nil {
			t.Fatal("expected duplicate id error")
		}
	})
	t.Run("duplicate execution", func(t *testing.T) {
		st := base()
		r := st.Releases[0]
		r.Status = StatusStandby
		st.Releases = append(st.Releases, r)
		if err := st.Validate(); err == nil {
			t.Fatal("expected duplicate execution error")
		}
	})
	t.Run("unknown current", func(t *testing.T) {
		st := base()
		id := int64(42)
		st.CurrentReleaseID = &id
		if err := st.Validate(); err == nil {
			t.Fatal("expected current error")
		}
	})
	t.Run("unknown previous", func(t *testing.T) {
		st := base()
		id := int64(42)
		st.Releases[0].PreviousReleaseID = &id
		if err := st.Validate(); err == nil {
			t.Fatal("expected previous error")
		}
	})
	t.Run("invalid status", func(t *testing.T) {
		st := base()
		st.Releases[0].Status = "weird"
		if err := st.Validate(); err == nil {
			t.Fatal("expected status error")
		}
	})
}

func TestDeployResponseJSONKeyOrderMatchesPython(t *testing.T) {
	prev := int64(3)
	resp := DeployResponse{
		DeployResult: DeployResult{
			OK:                true,
			Status:            StatusActive,
			ProjectSlug:       DefaultProjectSlug,
			ArtifactImageID:   "sha256:" + strings.Repeat("a", 64),
			ContainerName:     "cloudif-prod-h-abcdef01234567",
			PreviousReleaseID: &prev,
			PreSwitchSmoke:    SmokeProof{Status: 200, SHA256: "aa", Size: 16},
			PostSwitchSmoke:   SmokeProof{Status: 200, SHA256: "bb", Size: 16},
			Runtime: RuntimePolicy{
				User:           ContainerUser,
				ReadOnly:       true,
				CapDrop:        []string{"ALL"},
				PublishedPorts: []int{},
				NetworkAlias:   DefaultAlias,
			},
			AtomicSwitch:   true,
			RollbackReady:  true,
			SecretsExposed: false,
		},
		ReleaseID:  4,
		Idempotent: false,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"ok":true,"status":"active","project_slug":"atalhos-cloudif-iff1860746","artifact_image_id":"sha256:` +
		strings.Repeat("a", 64) +
		`","container_name":"cloudif-prod-h-abcdef01234567","previous_release_id":3,` +
		`"pre_switch_smoke":{"status":200,"sha256":"aa","size":16},` +
		`"post_switch_smoke":{"status":200,"sha256":"bb","size":16},` +
		`"runtime":{"user":"65532:65532","read_only":true,"cap_drop":["ALL"],"published_ports":[],"network_alias":"cloudif-prod-homologation"},` +
		`"atomic_switch":true,"rollback_ready":true,"secrets_exposed":false,"release_id":4,"idempotent":false}`
	if string(b) != want {
		t.Fatalf("deploy JSON mismatch\n got: %s\nwant: %s", b, want)
	}
}

func TestStatusResponseNullCurrentAndEmptyHistory(t *testing.T) {
	resp := StatusResponse{
		OK:             true,
		ProjectSlug:    DefaultProjectSlug,
		History:        []HistoryEntry{},
		PublicPath:     PublicPathBase + DefaultProjectSlug + "/",
		SecretsExposed: false,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"current":null`) {
		t.Fatalf("current should marshal as null: %s", b)
	}
	if !strings.Contains(string(b), `"history":[]`) {
		t.Fatalf("history should marshal as []: %s", b)
	}
}

func TestCodeOf(t *testing.T) {
	if got := CodeOf(Invalid(CodeImageNotFound)); got != CodeImageNotFound {
		t.Fatalf("CodeOf(validation) = %s", got)
	}
	if got := CodeOf(Operational(CodeCandidateNotRunning, "start", nil)); got != CodeCandidateNotRunning {
		t.Fatalf("CodeOf(operational) = %s", got)
	}
	if got := CodeOf(jsonError{}); got != CodeOperationFailed {
		t.Fatalf("CodeOf(unknown) = %s", got)
	}
}

type jsonError struct{}

func (jsonError) Error() string { return "boom" }
