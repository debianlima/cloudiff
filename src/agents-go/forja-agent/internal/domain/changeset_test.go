package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func shaHex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// The expected digests were produced by running the legacy
// _change_set_canonical_digest implementation (Python json.dumps with
// sort_keys=True, separators=(',',':'), ensure_ascii=False) over the same
// documents. They pin the canonical JSON encoder, including the escaping of
// control characters and quotes.
func TestCanonicalChangeSetDigestVectors(t *testing.T) {
	const slug = "atalhos-cloudif-iff1860746"
	const ref = "main"
	archive := shaHex("archive-bytes")
	contentSHA := shaHex("hello\n")

	tests := []struct {
		name   string
		title  string
		desc   string
		change []Change
		want   string
	}{
		{
			name:  "create-inline",
			title: "Ajusta a página inicial",
			desc:  "Descrição simples.",
			change: []Change{{
				Operation: "create", Path: "site/index.html", EffectivePath: "site/index.html",
				ContentBase64: "aGVsbG8K", ContentSHA256: contentSHA, Size: 6,
			}},
			want: "480133b887e1d84d8a26e151fe9f3b21a862600ffb4feb674affddaa82f092c8",
		},
		{
			name:  "update-delete",
			title: "Limpeza",
			desc:  "Remove páginas antigas.",
			change: []Change{
				{
					Operation: "update", Path: "site/pages/about.html", EffectivePath: "site/about.html",
					ContentBase64: "aGVsbG8K", ContentSHA256: contentSHA, Size: 6,
					ExpectedSHA256: shaHex("old"),
				},
				{Operation: "delete", Path: "site/old.html", EffectivePath: "site/old.html", ExpectedSHA256: shaHex("bye")},
			},
			want: "6a13899d4f7dcefe76a9acd79e20721013d8ac7b5fd54d7152893186a8e3ed78",
		},
		{
			name:  "mkdir",
			title: "Cria pasta",
			desc:  "",
			change: []Change{{
				Operation: "mkdir", Path: "site/assets", EffectivePath: "site/assets",
				ContentBase64: "", ContentSHA256: shaHex(""), Size: 0,
			}},
			want: "2612ea71cb287913689ac907bba87206851445eebabf29ce01b36eb1d24f1e55",
		},
		{
			name:  "escaping",
			title: "Título com \"aspas\" e \\ barra",
			desc:  "Descrição com \b backspace e ação: <tag> & fim",
			change: []Change{{
				Operation: "create", Path: "site/quote\"back\\slash.html", EffectivePath: "site/quote\"back\\slash.html",
				ContentBase64: "aGVsbG8K", ContentSHA256: contentSHA, Size: 6,
			}},
			want: "f8fed1198df1982cf05a9000e47caa8bb9a83041b107d0fb91dd55178ea311dc",
		},
		{
			name:  "artifact",
			title: "Artefato binário",
			desc:  "Conteúdo binário.",
			change: []Change{{
				Operation: "create", Path: "site/art.bin", EffectivePath: "site/art.bin",
				ArtifactID:    "art_" + strings.Repeat("a", 24),
				ContentSHA256: shaHex("\x00\x01\x02"), Size: 3,
			}},
			want: "b8b7be355145e382bba391b59ed64894c8bfcffd37d1f4028f0cb38e1eec52fb",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := CanonicalChangeSetDigest(slug, ref, archive, test.title, test.desc, test.change)
			if got != test.want {
				t.Fatalf("digest mismatch\n got %s\nwant %s", got, test.want)
			}
		})
	}
}

func validChangeSetPayload(t *testing.T) map[string]any {
	t.Helper()
	content := []byte("hello\n")
	change := map[string]any{
		"operation":      "create",
		"path":           "site/index.html",
		"content_base64": "aGVsbG8K",
		"content_sha256": SHA256Hex(content),
		"size":           len(content),
	}
	digest := CanonicalChangeSetDigest("projeto-teste", "main", shaHex("archive"),
		"Ajuste", "Descrição", []Change{{
			Operation: "create", Path: "site/index.html", EffectivePath: "site/index.html",
			ContentBase64: "aGVsbG8K", ContentSHA256: SHA256Hex(content), Size: int64(len(content)),
		}})
	return map[string]any{
		"project_slug":      "projeto-teste",
		"base_branch":       "main",
		"workspace_id":      "ws_" + strings.Repeat("b", 24),
		"change_set_digest": digest,
		"archive_sha256":    shaHex("archive"),
		"ref":               "main",
		"title":             "Ajuste",
		"description":       "Descrição",
		"changes":           []any{change},
		"trace_id":          "trace-1",
		"approval_id":       "apr_" + strings.Repeat("c", 20),
		"requested_by":      "operador",
	}
}

func TestValidateChangeSetAcceptsInlineCreate(t *testing.T) {
	payload := validChangeSetPayload(t)
	set, err := ValidateChangeSet(payload, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if set.Slug != "projeto-teste" || len(set.Changes) != 1 {
		t.Fatalf("unexpected result: %+v", set)
	}
	if set.Changes[0].ContentBase64 != "aGVsbG8K" || set.Changes[0].Size != 6 {
		t.Fatalf("content not normalized: %+v", set.Changes[0])
	}
}

func TestValidateChangeSetRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"missing field", func(p map[string]any) { delete(p, "trace_id") }, "invalid_request_fields"},
		{"extra field", func(p map[string]any) { p["extra"] = 1 }, "invalid_request_fields"},
		{"bad slug", func(p map[string]any) { p["project_slug"] = "Projeto!" }, "invalid_project_or_base"},
		{"base not main", func(p map[string]any) { p["base_branch"] = "dev" }, "invalid_project_or_base"},
		{"bad workspace", func(p map[string]any) { p["workspace_id"] = "ws_short" }, "invalid_workspace_or_digest"},
		{"bad digest", func(p map[string]any) { p["change_set_digest"] = "abc" }, "invalid_workspace_or_digest"},
		{"bad approval", func(p map[string]any) { p["approval_id"] = "apr_x" }, "invalid_approval_identity"},
		{"short title", func(p map[string]any) { p["title"] = "abc" }, "invalid_title_or_description"},
		{"empty changes", func(p map[string]any) { p["changes"] = []any{} }, "invalid_changes"},
		{"duplicate path", func(p map[string]any) {
			p["changes"] = append(p["changes"].([]any), p["changes"].([]any)[0])
		}, "duplicate_change_path"},
		{"traversal", func(p map[string]any) {
			change := map[string]any{"operation": "create", "path": "site/../etc/passwd", "content_base64": "", "content_sha256": SHA256Hex(nil), "size": 0}
			p["changes"] = []any{change}
		}, "invalid_change_path_or_operation"},
		{"bad operation", func(p map[string]any) {
			change := map[string]any{"operation": "chmod", "path": "site/a.html", "content_base64": "", "content_sha256": SHA256Hex(nil), "size": 0}
			p["changes"] = []any{change}
		}, "invalid_change_path_or_operation"},
		{"update without expected", func(p map[string]any) {
			change := map[string]any{"operation": "update", "path": "site/a.html", "content_base64": "aGVsbG8K", "content_sha256": SHA256Hex([]byte("hello\n")), "size": 6}
			p["changes"] = []any{change}
		}, "expected_sha256_required"},
		{"invalid base64", func(p map[string]any) {
			change := map[string]any{"operation": "create", "path": "site/a.html", "content_base64": "***", "content_sha256": SHA256Hex(nil), "size": 0}
			p["changes"] = []any{change}
		}, "invalid_content_base64"},
		{"content metadata", func(p map[string]any) {
			change := map[string]any{"operation": "create", "path": "site/a.html", "content_base64": "aGVsbG8K", "content_sha256": SHA256Hex(nil), "size": 6}
			p["changes"] = []any{change}
		}, "content_metadata_mismatch"},
		{"mkdir with artifact", func(p map[string]any) {
			change := map[string]any{"operation": "mkdir", "path": "site/x", "artifact_id": "art_" + strings.Repeat("d", 24), "content_base64": "", "content_sha256": SHA256Hex(nil), "size": 0}
			p["changes"] = []any{change}
		}, "invalid_mkdir_content"},
		{"artifact not staged", func(p map[string]any) {
			change := map[string]any{
				"operation": "create", "path": "site/a.bin", "artifact_id": "art_" + strings.Repeat("e", 24),
				"content_sha256": SHA256Hex([]byte("x")), "size": 1,
			}
			p["changes"] = []any{change}
		}, "invalid_artifact_metadata"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := validChangeSetPayload(t)
			test.mutate(payload)
			_, err := ValidateChangeSet(payload, nil)
			if err == nil {
				t.Fatalf("expected error %q, got nil", test.want)
			}
			validation, ok := err.(*ValidationError)
			if !ok || validation.Code != test.want {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestValidateChangeSetDigestMismatch(t *testing.T) {
	payload := validChangeSetPayload(t)
	payload["description"] = "outra descrição"
	_, err := ValidateChangeSet(payload, nil)
	validation, ok := err.(*ValidationError)
	if !ok || validation.Code != "change_set_digest_mismatch" {
		t.Fatalf("expected digest mismatch, got %v", err)
	}
}

func TestValidateChangeSetRejectsNullContent(t *testing.T) {
	payload := validChangeSetPayload(t)
	content := []byte{0x00, 0x41}
	change := map[string]any{
		"operation": "create", "path": "site/bin.html",
		"content_base64": "AEE=", "content_sha256": SHA256Hex(content), "size": len(content),
	}
	payload["changes"] = []any{change}
	payload = resign(t, payload, []Change{{
		Operation: "create", Path: "site/bin.html", EffectivePath: "site/bin.html",
		ContentBase64: "AEE=", ContentSHA256: SHA256Hex(content), Size: int64(len(content)),
	}})
	_, err := ValidateChangeSet(payload, nil)
	validation, ok := err.(*ValidationError)
	if !ok || validation.Code != "invalid_content" {
		t.Fatalf("expected invalid_content, got %v", err)
	}
}

// resign recomputes the digest after a payload mutation.
func resign(t *testing.T, payload map[string]any, changes []Change) map[string]any {
	t.Helper()
	payload["change_set_digest"] = CanonicalChangeSetDigest(
		str(payload["project_slug"]), str(payload["ref"]), str(payload["archive_sha256"]),
		str(payload["title"]), str(payload["description"]), changes)
	return payload
}

func TestValidSlugAndRepoName(t *testing.T) {
	if !ValidSlug("atalhos-cloudif-iff1860746") {
		t.Fatal("expected valid slug")
	}
	for _, value := range []string{"", "a", "A-b", "-x", "x!", strings.Repeat("a", 64)} {
		if ValidSlug(value) {
			t.Fatalf("expected %q to be rejected", value)
		}
	}
	if got := RepoName("projeto", "cloudif-"); got != "cloudif-projeto" {
		t.Fatalf("RepoName = %q", got)
	}
	if got := RepoName("cloudif-projeto", "cloudif-"); got != "cloudif-projeto" {
		t.Fatalf("RepoName double-prefixed = %q", got)
	}
	if got := LegacyRepoName("projeto", "cloudif-"); got != "cloudif-cloudif-projeto" {
		t.Fatalf("LegacyRepoName = %q", got)
	}
	// forgejo_repo_name() normalizes dots and underscores into dashes.
	if got := RepoName("projeto.teste_um", "cloudif-"); got != "cloudif-projeto-teste-um" {
		t.Fatalf("RepoName with punctuation = %q", got)
	}
}
