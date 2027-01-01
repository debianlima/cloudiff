package mapping

import "testing"

func TestBuildWHP(t *testing.T) {
	cases := []struct {
		stage, env, app string
	}{
		{"W", "w", "ciff-sgrep-v2-w-1"},
		{"H", "h", "ciff-sgrep-v2-h-2"},
		{"P", "p", "ciff-sgrep-v2-p-3"},
	}
	for _, tc := range cases {
		desc, err := Build("sgrep-v2", tc.stage, map[string]int{"W": 1, "H": 2, "P": 3}[tc.stage])
		if err != nil {
			t.Fatalf("build %s: %v", tc.stage, err)
		}
		if desc.Provider != "dokploy" {
			t.Fatalf("provider = %s", desc.Provider)
		}
		if desc.ProjectName != "ciff-sgrep-v2" || desc.EnvironmentName != tc.env || desc.AppName != tc.app {
			t.Fatalf("desc = %+v", desc)
		}
		if desc.Labels["cloudiff.provider"] != "dokploy" || desc.Labels["cloudiff.stage"] != tc.stage {
			t.Fatalf("labels = %+v", desc.Labels)
		}
	}
}

func TestBuildRejectsInvalid(t *testing.T) {
	if _, err := Build("Bad Slug!", "W", 1); err == nil {
		t.Fatal("expected invalid slug")
	}
	if _, err := Build("demo", "Q", 1); err == nil {
		t.Fatal("expected invalid stage")
	}
	if _, err := Build("demo", "W", -1); err == nil {
		t.Fatal("expected invalid slot")
	}
}

func TestPreviewIsDeterministicAndNotPR(t *testing.T) {
	a, err := Preview("demo", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Preview("demo", "feature/x")
	if a.AppName != b.AppName || !a.IsPreview || a.EnvironmentName != "preview" {
		t.Fatalf("preview not deterministic: %+v %+v", a, b)
	}
	if a.Stage == "W" || a.Stage == "H" || a.Stage == "P" {
		t.Fatalf("preview stage must be distinct: %s", a.Stage)
	}
	if _, err := Preview("demo", ""); err == nil {
		t.Fatal("expected branch required")
	}
}

func TestParseAppName(t *testing.T) {
	slug, stage, slot, ok := ParseAppName("ciff-sgrep-v2-h-2")
	if !ok || slug != "sgrep-v2" || stage != "H" || slot != 2 {
		t.Fatalf("parse = %s %s %d %v", slug, stage, slot, ok)
	}
	if _, _, _, ok := ParseAppName("ciff-demo-br-deadbeef"); ok {
		t.Fatal("branch preview must not parse as W/H/P")
	}
}
