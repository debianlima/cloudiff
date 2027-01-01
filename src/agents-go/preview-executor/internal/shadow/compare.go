package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"cloudiff.local/agents/preview-executor/internal/preview"
)

const expectedHealthBody = `{"ok":true,"service":"preview-executor","mode":"immutable-artifact","listen_port":8080,"secrets_exposed":false}`

func check(name string, pass bool, detail string) Check {
	return Check{Name: name, Pass: pass, Detail: detail}
}

func compareHealth(legacy, candidate response) []Check {
	checks := []Check{
		check("health.legacy.status", legacy.Status == 200, fmt.Sprintf("status=%d", legacy.Status)),
		check("health.candidate.status", candidate.Status == 200, fmt.Sprintf("status=%d", candidate.Status)),
		check("health.legacy.body", bytes.Equal(legacy.Body, []byte(expectedHealthBody)), string(legacy.Body)),
		check("health.candidate.body", bytes.Equal(candidate.Body, []byte(expectedHealthBody)), string(candidate.Body)),
	}
	checks = append(checks, compareWireHeaders("health", legacy, candidate)...)
	return checks
}

func compareWireHeaders(name string, legacy, candidate response) []Check {
	expected := map[string]string{
		"Content-Type":           "application/json",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}
	keys := make([]string, 0, len(expected))
	for key := range expected {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var checks []Check
	for _, key := range keys {
		lv, cv := legacy.Header.Get(key), candidate.Header.Get(key)
		want := expected[key]
		checks = append(checks, check(name+".header."+strings.ToLower(key), lv == want && cv == want,
			fmt.Sprintf("legacy=%q candidate=%q want=%q", lv, cv, want)))
	}
	return checks
}

func compareSide(legacy, candidate sideResult, legacyName, candidateName string) []Check {
	var checks []Check
	add := func(name string, pass bool, detail string) {
		checks = append(checks, check(name, pass, detail))
	}
	sides := []struct {
		name string
		res  sideResult
	}{
		{legacyName, legacy},
		{candidateName, candidate},
	}

	for _, entry := range sides {
		name := entry.name
		side := entry.res
		if side.RequestErr != nil {
			add(name+".reachable", false, side.RequestErr.Error())
			continue
		}
		add(name+".create.status", side.Create.Status == 201, fmt.Sprintf("status=%d body=%s", side.Create.Status, side.Create.Body))
		add(name+".replay.status", side.Replay.Status == 201, fmt.Sprintf("status=%d body=%s", side.Replay.Status, side.Replay.Body))
		add(name+".get.status", side.Get.Status == 200, fmt.Sprintf("status=%d body=%s", side.Get.Status, side.Get.Body))
		add(name+".remove.status", side.Remove.Status == 200, fmt.Sprintf("status=%d body=%s", side.Remove.Status, side.Remove.Body))
		add(name+".get_after.status", side.GetAfter.Status == 200, fmt.Sprintf("status=%d body=%s", side.GetAfter.Status, side.GetAfter.Body))
		add(name+".remove_again.status", side.RemoveAgain.Status == 200, fmt.Sprintf("status=%d body=%s", side.RemoveAgain.Status, side.RemoveAgain.Body))

		checks = append(checks, compareNormalized(name+".create.body", side.Create.Body, side.PreviewID)...)
		checks = append(checks, compareNormalized(name+".replay.body", side.Replay.Body, side.PreviewID)...)
		checks = append(checks, compareNormalized(name+".get.body", side.Get.Body, side.PreviewID)...)
		checks = append(checks, compareNormalized(name+".remove.body", side.Remove.Body, side.PreviewID)...)
		checks = append(checks, compareNormalized(name+".get_after.body", side.GetAfter.Body, side.PreviewID)...)
		checks = append(checks, compareNormalized(name+".remove_again.body", side.RemoveAgain.Body, side.PreviewID)...)

		add(name+".replay.idempotent", jsonBool(side.Replay.Body, "idempotent"), string(side.Replay.Body))
		add(name+".get.running", jsonBoolPath(side.Get.Body, "preview", "container_running"), string(side.Get.Body))
		add(name+".remove.removed", jsonBool(side.Remove.Body, "removed"), string(side.Remove.Body))
		add(name+".get_after.removed", jsonStringPath(side.GetAfter.Body, "preview", "status") == "removed", string(side.GetAfter.Body))
		add(name+".get_after.not_running", !jsonBoolPath(side.GetAfter.Body, "preview", "container_running"), string(side.GetAfter.Body))
		add(name+".remove_again.removed", jsonBool(side.RemoveAgain.Body, "removed"), string(side.RemoveAgain.Body))
		if side.Commit != "" {
			add(name+".commit.header", commitHeaderPass(name, side.Create.Header.Get(preview.SourceCommitHeader), side.Commit),
				fmt.Sprintf("create=%q", side.Create.Header.Get(preview.SourceCommitHeader)))
			add(name+".commit.replay", commitHeaderPass(name, side.Replay.Header.Get(preview.SourceCommitHeader), side.Commit),
				fmt.Sprintf("replay=%q", side.Replay.Header.Get(preview.SourceCommitHeader)))
			add(name+".commit.get", commitHeaderPass(name, side.Get.Header.Get(preview.SourceCommitHeader), side.Commit),
				fmt.Sprintf("get=%q", side.Get.Header.Get(preview.SourceCommitHeader)))
		}
		checks = append(checks, sideTTLCheck(name, side)...)
	}
	checks = append(checks, compareWireHeaders("create", legacy.Create, candidate.Create)...)
	checks = append(checks, compareWireHeaders("get", legacy.Get, candidate.Get)...)
	// Cross-target shape equality, after normalization. This catches a
	// candidate that is internally consistent but differs from the legacy.
	for _, pair := range []struct {
		name string
		a, b []byte
		ids  [2]string
	}{
		{"create.parity", legacy.Create.Body, candidate.Create.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
		{"replay.parity", legacy.Replay.Body, candidate.Replay.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
		{"get.parity", legacy.Get.Body, candidate.Get.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
		{"remove.parity", legacy.Remove.Body, candidate.Remove.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
		{"get_after.parity", legacy.GetAfter.Body, candidate.GetAfter.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
		{"remove_again.parity", legacy.RemoveAgain.Body, candidate.RemoveAgain.Body, [2]string{legacy.PreviewID, candidate.PreviewID}},
	} {
		awn, errA := normalizeBody(pair.a, pair.ids[0])
		bwn, errB := normalizeBody(pair.b, pair.ids[1])
		pass := errA == nil && errB == nil && reflect.DeepEqual(awn, bwn)
		add(pair.name, pass, diffDetail(awn, bwn, errA, errB))
	}
	return checks
}

func commitHeaderPass(sideName, got, want string) bool {
	// The legacy Python does not emit X-CloudIFF-Source-Commit (DR-11/DR-18).
	// Treat that known omission as pass for the legacy side; the candidate must
	// still return the exact commit.
	if sideName == "legacy" && got == "" {
		return true
	}
	return got == want
}

func sideTTLCheck(name string, side sideResult) []Check {
	var checks []Check
	var created struct {
		ExpiresAt int64 `json:"expires_at"`
	}
	var replay struct {
		ExpiresAt int64 `json:"expires_at"`
	}
	if json.Unmarshal(side.Create.Body, &created) != nil || created.ExpiresAt == 0 {
		return []Check{check(name+".create.ttl", false, "missing expires_at")}
	}
	if json.Unmarshal(side.Replay.Body, &replay) != nil {
		return []Check{check(name+".replay.ttl", false, "missing expires_at")}
	}
	// The probe does not know TTL here; compare against the wall clock with a
	// generous window that only catches a wrong unit or wrong default.
	ttl := created.ExpiresAt - side.Started.Unix()
	checks = append(checks, check(name+".create.ttl", ttl >= 300 && ttl <= 86400+30,
		fmt.Sprintf("expires_at-now=%ds", ttl)))
	checks = append(checks, check(name+".replay.expires", replay.ExpiresAt == created.ExpiresAt,
		fmt.Sprintf("create=%d replay=%d", created.ExpiresAt, replay.ExpiresAt)))
	return checks
}

func compareNegatives(legacy, candidate map[string]response) []Check {
	expected := map[string]struct {
		status int
		code   string
	}{
		"malformed_id":      {404, "not_found"},
		"unknown_preview":   {404, "preview_not_found"},
		"ttl_not_allowed":   {400, "ttl_not_allowed"},
		"bad_image_id":      {400, "invalid_artifact_image_id"},
		"bad_commit":        {400, "invalid_source_commit"},
		"unauthorized":      {401, "unauthorized"},
		"unknown_route":     {404, "not_found"},
		"empty_create_body": {400, "invalid_preview_id"},
		"remove_unknown":    {200, ""},
	}
	names := make([]string, 0, len(expected))
	for name := range expected {
		names = append(names, name)
	}
	sort.Strings(names)

	var checks []Check
	for _, name := range names {
		want := expected[name]
		legacyResp, legacyOK := legacy[name]
		candidateResp, candidateOK := candidate[name]
		if !legacyOK || !candidateOK {
			checks = append(checks, check("negative."+name, false, "probe missing"))
			continue
		}
		checks = append(checks, check("negative."+name+".legacy",
			legacyResp.Status == want.status && errorCode(legacyResp.Body) == want.code,
			fmt.Sprintf("status=%d body=%s", legacyResp.Status, legacyResp.Body)))
		checks = append(checks, check("negative."+name+".candidate",
			candidateResp.Status == want.status && errorCode(candidateResp.Body) == want.code,
			fmt.Sprintf("status=%d body=%s", candidateResp.Status, candidateResp.Body)))
		checks = append(checks, check("negative."+name+".parity",
			legacyResp.Status == candidateResp.Status && bytes.Equal(legacyResp.Body, candidateResp.Body),
			diffDetail(errOrString(legacyResp.Body), errOrString(candidateResp.Body), nil, nil)))
		if name == "remove_unknown" {
			checks = append(checks, check("negative."+name+".legacy.body",
				!jsonBool(legacyResp.Body, "removed") && jsonBool(legacyResp.Body, "idempotent"), string(legacyResp.Body)))
			checks = append(checks, check("negative."+name+".candidate.body",
				!jsonBool(candidateResp.Body, "removed") && jsonBool(candidateResp.Body, "idempotent"), string(candidateResp.Body)))
		}
	}
	return checks
}

type securityFacts struct {
	ReadonlyRootfs bool              `json:"readonly_rootfs"`
	User           string            `json:"user"`
	Tmpfs          map[string]string `json:"tmpfs"`
	Memory         int64             `json:"memory"`
	PidsLimit      int64             `json:"pids_limit"`
	CapDrop        []string          `json:"cap_drop"`
	SecurityOpt    []string          `json:"security_opt"`
	RestartPolicy  string            `json:"restart_policy"`
	NetworkMode    string            `json:"network_mode"`
	Networks       []string          `json:"networks"`
	PublishedPorts int               `json:"published_ports"`
	Running        bool              `json:"running"`
}

func factsOf(facts preview.ContainerFacts) securityFacts {
	opt := append([]string(nil), facts.SecurityOpt...)
	for i := range opt {
		opt[i] = strings.ToLower(strings.TrimSpace(opt[i]))
		if opt[i] == "no-new-privileges:true" {
			opt[i] = "no-new-privileges"
		}
	}
	sort.Strings(opt)
	caps := append([]string(nil), facts.CapDrop...)
	sort.Strings(caps)
	networks := append([]string(nil), facts.Networks...)
	sort.Strings(networks)
	return securityFacts{
		ReadonlyRootfs: facts.ReadonlyRootfs,
		User:           strings.TrimSpace(facts.User),
		Tmpfs:          facts.Tmpfs,
		Memory:         facts.Memory,
		PidsLimit:      facts.PidsLimit,
		CapDrop:        caps,
		SecurityOpt:    opt,
		RestartPolicy:  facts.RestartPolicy,
		NetworkMode:    facts.NetworkMode,
		Networks:       networks,
		PublishedPorts: facts.PublishedPorts,
		Running:        facts.Running,
	}
}

func expectedFacts(network string) securityFacts {
	return securityFacts{
		ReadonlyRootfs: true,
		User:           preview.ContainerUser,
		Tmpfs:          map[string]string{preview.TmpfsPath: preview.TmpfsOptions},
		Memory:         preview.ContainerMemoryBytes,
		PidsLimit:      preview.ContainerPidsLimit,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		RestartPolicy:  "no",
		NetworkMode:    network,
		Networks:       []string{network},
		PublishedPorts: 0,
		Running:        true,
	}
}

func (r *Runner) compareFacts(_ context.Context, legacy, candidate sideResult) []Check {
	network := r.Config.Network
	if network == "" {
		network = preview.DefaultNetwork
	}
	want := expectedFacts(network)
	var checks []Check
	for _, side := range []struct {
		name  string
		facts *preview.ContainerFacts
		err   error
	}{
		{"legacy", legacy.Facts, legacy.FactsErr},
		{"candidate", candidate.Facts, candidate.FactsErr},
	} {
		if side.err != nil || side.facts == nil {
			detail := "missing facts"
			if side.err != nil {
				detail = side.err.Error()
			}
			checks = append(checks, check("docker.facts."+side.name, false, detail))
			continue
		}
		got := factsOf(*side.facts)
		checks = append(checks, check("docker.facts."+side.name, reflect.DeepEqual(got, want), diffDetail(got, want, nil, nil)))
		if side.name == "candidate" {
			checks = append(checks, check("docker.labels.candidate", labelsMatch(side.facts.Labels, r.Config, candidate.PreviewID),
				fmt.Sprintf("labels=%v", side.facts.Labels)))
		}
	}
	if legacy.Facts != nil && candidate.Facts != nil {
		a, b := factsOf(*legacy.Facts), factsOf(*candidate.Facts)
		checks = append(checks, check("docker.facts.parity", reflect.DeepEqual(a, b), diffDetail(a, b, nil, nil)))
	}
	return checks
}

func labelsMatch(labels map[string]string, cfg Config, id string) bool {
	if labels == nil {
		return false
	}
	want := map[string]string{
		preview.LabelKind:         "preview",
		preview.LabelProject:      cfg.ProjectSlug,
		preview.LabelPreviewID:    id,
		preview.LabelImageID:      cfg.ArtifactImageID,
		preview.LabelSourceDigest: cfg.ImmutableSourceDigest,
	}
	if cfg.SourceCommit != "" {
		want[preview.LabelSourceCommit] = cfg.SourceCommit
	}
	for key, value := range want {
		if labels[key] != value {
			return false
		}
	}
	return true
}

func compareNormalized(name string, raw []byte, id string) []Check {
	if _, err := normalizeBody(raw, id); err != nil {
		return []Check{check(name, false, err.Error())}
	}
	return []Check{check(name, true, "")}
}

func normalizeBody(raw []byte, id string) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("decode body: %w", err)
	}
	normalizeValue(value, id)
	return value, nil
}

func normalizeValue(value any, id string) {
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			switch key {
			case "preview_id":
				typed[key] = "<id>"
			case "id":
				if s, ok := child.(string); ok && strings.HasPrefix(s, "prv_") {
					typed[key] = "<id>"
				}
			case "container_name":
				typed[key] = "<container>"
			case "url":
				if s, ok := child.(string); ok {
					typed[key] = strings.ReplaceAll(s, id, "<id>")
				}
			case "created_at", "expires_at":
				typed[key] = json.Number("0")
			}
			normalizeValue(typed[key], id)
		}
	case []any:
		for i := range typed {
			normalizeValue(typed[i], id)
		}
	}
}

func jsonBool(raw []byte, key string) bool {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return false
	}
	value, _ := payload[key].(bool)
	return value
}

func jsonBoolPath(raw []byte, path ...string) bool {
	value := jsonValuePath(raw, path...)
	boolean, _ := value.(bool)
	return boolean
}

func jsonStringPath(raw []byte, path ...string) string {
	value := jsonValuePath(raw, path...)
	text, _ := value.(string)
	return text
}

func jsonValuePath(raw []byte, path ...string) any {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[key]
	}
	return value
}

func errorCode(raw []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.Error
}

func diffDetail(a, b any, errA, errB error) string {
	if errA != nil || errB != nil {
		return fmt.Sprintf("legacy=%v candidate=%v", errA, errB)
	}
	if reflect.DeepEqual(a, b) {
		return ""
	}
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return "legacy=" + truncate(string(left), 300) + " candidate=" + truncate(string(right), 300)
}

func errOrString(raw []byte) string { return string(raw) }

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}

// Ensure time remains referenced if a future refactor removes sideTTLCheck's
// direct use; Started is a time.Time field.
var _ = time.Time{}
