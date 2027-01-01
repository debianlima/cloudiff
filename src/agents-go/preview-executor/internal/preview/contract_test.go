package preview

import (
	"strings"
	"testing"
)

func TestParseCreateRequestDefaults(t *testing.T) {
	body := []byte(`{"preview_id":"prv_0123456789abcdef0123","project_slug":"` + DefaultProjects[0] + `","artifact_image_id":"sha256:` + hex64('a') + `","immutable_source_digest":"` + hex64('b') + `"}`)
	req, aerr := ParseCreateRequest(body, "")
	if aerr != nil {
		t.Fatalf("parse: %v", aerr)
	}
	if req.TTLSeconds != DefaultTTLSeconds {
		t.Errorf("ttl = %d, want %d", req.TTLSeconds, DefaultTTLSeconds)
	}
	if req.SourceCommit != "" {
		t.Errorf("commit = %q", req.SourceCommit)
	}
}

func TestParseCreateRequestTTLCoercions(t *testing.T) {
	base := `{"preview_id":"prv_0123456789abcdef0123","project_slug":"` + DefaultProjects[0] + `","artifact_image_id":"sha256:` + hex64('a') + `","immutable_source_digest":"` + hex64('b') + `","ttl_seconds":%s}`
	cases := []struct {
		raw  string
		want int64
		code string
	}{
		{`null`, 3600, ""},
		{`0`, 3600, ""},
		{`"0"`, 0, ""},
		{`3600`, 3600, ""},
		{`"3600"`, 3600, ""},
		{`3600.9`, 3600, ""},
		{`299`, 299, ""},
		{`"abc"`, 0, "invalid_ttl"},
	}
	for _, tc := range cases {
		req, aerr := ParseCreateRequest([]byte(strings.Replace(base, "%s", tc.raw, 1)), "")
		if tc.code != "" {
			if aerr == nil || aerr.Code != tc.code {
				t.Errorf("ttl %s: error = %+v, want %s", tc.raw, aerr, tc.code)
			}
			continue
		}
		if aerr != nil {
			t.Errorf("ttl %s: unexpected error %v", tc.raw, aerr)
			continue
		}
		if req.TTLSeconds != tc.want {
			t.Errorf("ttl %s = %d, want %d", tc.raw, req.TTLSeconds, tc.want)
		}
	}
}

func TestParseCreateRequestSourceCommit(t *testing.T) {
	commit := hex40('c')
	body := []byte(`{"preview_id":"prv_0123456789abcdef0123","project_slug":"` + DefaultProjects[0] + `","artifact_image_id":"sha256:` + hex64('a') + `","immutable_source_digest":"` + hex64('b') + `","source_commit":"` + commit + `"}`)

	req, aerr := ParseCreateRequest(body, "")
	if aerr != nil || req.SourceCommit != commit {
		t.Fatalf("body commit: req=%+v err=%v", req, aerr)
	}

	req, aerr = ParseCreateRequest(body, strings.ToUpper(commit))
	if aerr != nil || req.SourceCommit != commit {
		t.Fatalf("header normalization: req=%+v err=%v", req, aerr)
	}

	other := strings.ToUpper(hex40('d'))
	_, aerr = ParseCreateRequest(body, other)
	if aerr == nil || aerr.Status != 400 || aerr.Code != "source_commit_mismatch" {
		t.Fatalf("mismatch: error = %+v", aerr)
	}

	if _, aerr = ParseCreateRequest(body, "deadbeef"); aerr == nil || aerr.Code != "invalid_source_commit" {
		t.Fatalf("short header: error = %+v", aerr)
	}
}

func TestParseCreateRequestInvalidJSON(t *testing.T) {
	if _, aerr := ParseCreateRequest([]byte(`{"preview_id":`), ""); aerr == nil || aerr.Code != "invalid_json" {
		t.Fatalf("error = %+v", aerr)
	}
	if _, aerr := ParseCreateRequest([]byte(`[]`), ""); aerr == nil || aerr.Code != "invalid_json" {
		t.Fatalf("array: error = %+v", aerr)
	}
	if _, aerr := ParseCreateRequest(nil, ""); aerr != nil {
		t.Fatalf("empty body should parse as empty object: %v", aerr)
	}
}

func TestPreviewURLAndContainerName(t *testing.T) {
	if got, want := PreviewURL("https://cloudiff.duckdns.org/", "prv_0123456789abcdef0123"),
		"https://cloudiff.duckdns.org/preview/prv_0123456789abcdef0123/"; got != want {
		t.Errorf("url = %q, want %q", got, want)
	}
	if got, want := ContainerName("prv_0123456789abcdef0123"), "cloudif-prv-0123456789abcdef0123"; got != want {
		t.Errorf("container = %q, want %q", got, want)
	}
}

func TestCreateRequestValidateOrder(t *testing.T) {
	allowed := SlugSet(DefaultProjects)
	req := validCreate()
	req.PreviewID = "bad"
	req.ProjectSlug = "also-bad"
	if aerr := req.Validate(allowed); aerr == nil || aerr.Code != "invalid_preview_id" {
		t.Fatalf("order: %+v", aerr)
	}
	req = validCreate()
	req.ProjectSlug = ""
	if aerr := req.Validate(allowed); aerr == nil || aerr.Code != "project_not_allowed" {
		t.Fatalf("project: %+v", aerr)
	}
}

func TestSlugSet(t *testing.T) {
	set := SlugSet([]string{"a", "b"})
	if len(set) != 2 {
		t.Fatalf("set = %v", set)
	}
	if _, ok := set["a"]; !ok {
		t.Error("missing a")
	}
}
