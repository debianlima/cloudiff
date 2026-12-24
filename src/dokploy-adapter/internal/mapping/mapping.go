// Package mapping translates CloudIFF W/H/P (and branch previews) to the
// Dokploy project/environment/application hierarchy, with provider=dokploy.
package mapping

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
)

var (
	slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	appRe  = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]{0,62})$`)
)

type Descriptor struct {
	Provider        string            `json:"provider"`
	ProjectSlug     string            `json:"projectSlug"`
	Stage           string            `json:"stage"`
	Slot            int               `json:"slot"`
	ProjectName     string            `json:"projectName"`
	EnvironmentName string            `json:"environmentName"`
	AppName         string            `json:"appName"`
	Labels          map[string]string `json:"labels"`
	IsPreview       bool              `json:"isPreview,omitempty"`
	BranchHash      string            `json:"branchHash,omitempty"`
}

func StageEnvironment(stage string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(stage)) {
	case "W":
		return "w", nil
	case "H":
		return "h", nil
	case "P":
		return "p", nil
	default:
		return "", errors.New("invalid_stage_expected_W_H_P")
	}
}

// Build maps W/H/P slot N to ciff-<slug> / <w|h|p> / ciff-<slug>-<stage>-<slot>.
func Build(projectSlug, stage string, slot int) (Descriptor, error) {
	slug := strings.ToLower(strings.TrimSpace(projectSlug))
	if !slugRe.MatchString(slug) {
		return Descriptor{}, errors.New("invalid_project_slug")
	}
	env, err := StageEnvironment(stage)
	if err != nil {
		return Descriptor{}, err
	}
	if slot < 0 || slot > 9999 {
		return Descriptor{}, errors.New("invalid_slot")
	}
	stageUpper := strings.ToUpper(strings.TrimSpace(stage))
	appName := AppName(slug, env, slot)
	desc := Descriptor{
		Provider:        "dokploy",
		ProjectSlug:     slug,
		Stage:           stageUpper,
		Slot:            slot,
		ProjectName:     "ciff-" + slug,
		EnvironmentName: env,
		AppName:         appName,
		Labels: map[string]string{
			"cloudiff.project":  slug,
			"cloudiff.stage":    stageUpper,
			"cloudiff.slot":     itoa(slot),
			"cloudiff.provider": "dokploy",
		},
	}
	return desc, nil
}

// Preview maps a branch preview (never Dokploy's PR preview) to the preview
// environment with a deterministic hash-derived app name.
func Preview(projectSlug, branch string) (Descriptor, error) {
	slug := strings.ToLower(strings.TrimSpace(projectSlug))
	if !slugRe.MatchString(slug) {
		return Descriptor{}, errors.New("invalid_project_slug")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return Descriptor{}, errors.New("branch_required")
	}
	sum := sha256.Sum256([]byte(branch))
	hash := hex.EncodeToString(sum[:])[:8]
	appName := "ciff-" + slug + "-br-" + hash
	if !appRe.MatchString(appName) {
		return Descriptor{}, errors.New("invalid_preview_app_name")
	}
	return Descriptor{
		Provider:        "dokploy",
		ProjectSlug:     slug,
		Stage:           "PREVIEW",
		Slot:            0,
		ProjectName:     "ciff-" + slug,
		EnvironmentName: "preview",
		AppName:         appName,
		IsPreview:       true,
		BranchHash:      hash,
		Labels: map[string]string{
			"cloudiff.project":  slug,
			"cloudiff.stage":    "PREVIEW",
			"cloudiff.provider": "dokploy",
			"cloudiff.branch":   hash,
		},
	}, nil
}

func AppName(slug, env string, slot int) string {
	if slot > 0 {
		return "ciff-" + slug + "-" + env + "-" + itoa(slot)
	}
	return "ciff-" + slug + "-" + env
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func ParseAppName(appName string) (slug, stage string, slot int, ok bool) {
	// ciff-<slug>-<w|h|p>-<slot> ; slug may contain '-' so parse from the right
	parts := strings.Split(appName, "-")
	if len(parts) < 4 || parts[0] != "ciff" {
		return "", "", 0, false
	}
	env := parts[len(parts)-2]
	slotText := parts[len(parts)-1]
	if env != "w" && env != "h" && env != "p" {
		return "", "", 0, false
	}
	slot = 0
	for _, ch := range slotText {
		if ch < '0' || ch > '9' {
			return "", "", 0, false
		}
		slot = slot*10 + int(ch-'0')
	}
	slug = strings.Join(parts[1:len(parts)-2], "-")
	return slug, strings.ToUpper(env), slot, true
}
