package dockerops

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Policy is the compiled allowlist that constrains every DockerOps call. It
// can only be built through CompilePolicy or DefaultPolicy, which anchor every
// pattern and validate every root; the zero Policy allows nothing.
type Policy struct {
	containerNames []*regexp.Regexp
	containerIDs   []string // lowercase hex, 12..64 chars
	imageRepos     []*regexp.Regexp
	imageIDs       []string // lowercase hex without the sha256: prefix
	networks       []*regexp.Regexp
	buildRoots     []string
	hostPathRoots  []string
}

// PolicySpec is the string form of Policy. Patterns are regexps anchored by
// CompilePolicy; roots must be absolute directories. Empty lists deny that
// category entirely.
type PolicySpec struct {
	// ContainerNames are regexps for the full container names this agent may
	// address by name.
	ContainerNames []string
	// ContainerIDs are full 64-hex container IDs, or 12..64 hex prefixes, the
	// only IDs accepted as container references.
	ContainerIDs []string
	// ImageRepos are regexps matched against the repository part of an image
	// reference (registry/name without :tag or @digest).
	ImageRepos []string
	// ImageIDs are full sha256 image IDs (with or without the "sha256:"
	// prefix) or 12..64 hex prefixes the only IDs accepted as image references.
	ImageIDs []string
	// Networks are regexps for the network names this agent may touch.
	Networks []string
	// BuildRoots are absolute directories under which Build contexts (and
	// Dockerfiles) must live.
	BuildRoots []string
	// HostPathRoots are absolute directories under which bind-mount sources
	// and env files must live.
	HostPathRoots []string
}

// CompilePolicy validates spec and returns a fail-closed compiled Policy.
func CompilePolicy(spec PolicySpec) (Policy, error) {
	var p Policy
	var err error
	if p.containerNames, err = compilePatterns("container names allowlist", spec.ContainerNames); err != nil {
		return Policy{}, err
	}
	if p.imageRepos, err = compilePatterns("image allowlist", spec.ImageRepos); err != nil {
		return Policy{}, err
	}
	if p.networks, err = compilePatterns("network allowlist", spec.Networks); err != nil {
		return Policy{}, err
	}
	if p.containerIDs, err = normalizeIDs("container id allowlist", spec.ContainerIDs, false); err != nil {
		return Policy{}, err
	}
	if p.imageIDs, err = normalizeIDs("image id allowlist", spec.ImageIDs, true); err != nil {
		return Policy{}, err
	}
	if p.buildRoots, err = cleanRoots("build root", spec.BuildRoots); err != nil {
		return Policy{}, err
	}
	if p.hostPathRoots, err = cleanRoots("host path root", spec.HostPathRoots); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// DefaultPolicy is the CloudIFF allowlist: only cloudif-* containers, cloudif
// images and cloudif networks, with build contexts under
// /etc/komodo/stacks and mounted host paths under /etc/komodo/stacks or
// /srv/cloudif/stage-runtime. No container or image IDs are allowlisted until
// an operator adds them explicitly.
func DefaultPolicy() Policy {
	p, err := CompilePolicy(PolicySpec{
		ContainerNames: []string{`cloudif-[A-Za-z0-9][A-Za-z0-9_.-]*`},
		ImageRepos:     []string{`cloudif/[a-z0-9][a-z0-9._-]*`, `cloudif-[a-z0-9][a-z0-9._-]*`},
		Networks:       []string{`cloudif[-_][A-Za-z0-9_.-]+`},
		BuildRoots:     []string{"/etc/komodo/stacks"},
		HostPathRoots:  []string{"/etc/komodo/stacks", "/srv/cloudif/stage-runtime"},
	})
	if err != nil {
		panic("dockerops: invalid default policy: " + err.Error())
	}
	return p
}

func compilePatterns(field string, patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	seen := map[string]bool{}
	for _, raw := range patterns {
		if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\r\n\x00") {
			return nil, fmt.Errorf("%w: %s contains an empty or malformed pattern", ErrInvalid, field)
		}
		if seen[raw] {
			continue
		}
		re, err := regexp.Compile("^(?:" + raw + ")$")
		if err != nil {
			return nil, fmt.Errorf("%w: %s has an invalid pattern: %v", ErrInvalid, field, err)
		}
		if re.MatchString("") {
			return nil, fmt.Errorf("%w: %s pattern matches the empty string", ErrInvalid, field)
		}
		seen[raw] = true
		out = append(out, re)
	}
	return out, nil
}

func normalizeIDs(field string, ids []string, allowSHA256Prefix bool) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		id := raw
		if allowSHA256Prefix {
			id = strings.TrimPrefix(id, "sha256:")
		}
		if !reHexID.MatchString(id) {
			return nil, fmt.Errorf("%w: %s entries must be 12-64 lowercase hex characters", ErrInvalid, field)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

func cleanRoots(field string, roots []string) ([]string, error) {
	out := make([]string, 0, len(roots))
	seen := map[string]bool{}
	for _, raw := range roots {
		if raw == "" || strings.ContainsAny(raw, "\x00\r\n,") {
			return nil, fmt.Errorf("%w: %s is empty or contains forbidden characters", ErrInvalid, field)
		}
		if !isAbsPath(raw) {
			return nil, fmt.Errorf("%w: %s must be absolute", ErrInvalid, field)
		}
		clean := filepath.Clean(raw)
		if filepath.Dir(clean) == clean {
			return nil, fmt.Errorf("%w: %s must not be a filesystem root", ErrInvalid, field)
		}
		if !seen[clean] {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out, nil
}

// --- syntax regexps -------------------------------------------------------

var (
	reContainerID   = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	reContainerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	reNetworkName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	reEnvKey        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	reTag           = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	reDigest        = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reImageIDRef    = regexp.MustCompile(`^sha256:[0-9a-f]{12,64}$`)
	reHexID         = regexp.MustCompile(`^[0-9a-f]{12,64}$`)
	reHex64         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reLabelKey      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	reLabelValue    = regexp.MustCompile(`^[A-Za-z0-9_.:/@+-]{0,255}$`)
	reContainerPath = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
	reEntrypoint    = regexp.MustCompile(`^[A-Za-z0-9_./][A-Za-z0-9_./-]{0,255}$`)
	reBuildTarget   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	rePathSegment   = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// Docker image repository grammar: optional registry/domain, then one or more
// lowercase path components. Tag and digest are parsed separately.
const (
	repoComponent   = `[a-z0-9]+(?:(?:[._]|__|[-]+)[a-z0-9]+)*`
	domainComponent = `(?:[a-z0-9]|[a-z0-9][a-z0-9-]*[a-z0-9])`
)

var reImageRepo = regexp.MustCompile(
	`^(?:` + domainComponent + `(?:\.` + domainComponent + `)*(?::[0-9]{1,5})?/)?` +
		repoComponent + `(?:/` + repoComponent + `)*$`)

// --- policy checks --------------------------------------------------------

func matchAny(patterns []*regexp.Regexp, value string) bool {
	for _, re := range patterns {
		if re != nil && re.MatchString(value) {
			return true
		}
	}
	return false
}

// idAllowed reports whether ref (12..64 lowercase hex) equals an allowlisted
// ID or is an unambiguous prefix of a full allowlisted 64-hex ID.
func idAllowed(allowed []string, ref string) bool {
	if !reHexID.MatchString(ref) {
		return false
	}
	for _, id := range allowed {
		if ref == id {
			return true
		}
		if len(id) == 64 && len(ref) < 64 && strings.HasPrefix(id, ref) {
			return true
		}
	}
	return false
}

func (p Policy) checkContainerRef(ref string) error {
	if reContainerID.MatchString(ref) {
		if idAllowed(p.containerIDs, ref) {
			return nil
		}
		return &InputError{Field: "container", Reason: "container id is not in the container allowlist", Err: ErrNotAllowed}
	}
	return p.checkContainerName("container", ref)
}

func (p Policy) checkContainerName(field, name string) error {
	if !reContainerName.MatchString(name) {
		return &InputError{Field: field, Reason: "invalid container name", Err: ErrInvalid}
	}
	if !matchAny(p.containerNames, name) {
		return &InputError{Field: field, Reason: "container name is not in the container allowlist", Err: ErrNotAllowed}
	}
	return nil
}

func (p Policy) checkNetwork(network string) error {
	if !reNetworkName.MatchString(network) {
		return &InputError{Field: "network", Reason: "invalid network name", Err: ErrInvalid}
	}
	if !matchAny(p.networks, network) {
		return &InputError{Field: "network", Reason: "network name is not in the network allowlist", Err: ErrNotAllowed}
	}
	return nil
}

// imageParts is the parsed form of an image reference.
type imageParts struct {
	repo    string
	tag     string
	digest  string
	imageID string // set only for sha256:<hex> image IDs
}

func parseImageRef(ref string) (imageParts, error) {
	if ref == "" || len(ref) > 300 || strings.ContainsAny(ref, " \t\r\n\x00") {
		return imageParts{}, ErrInvalid
	}
	var parts imageParts
	rest := ref
	if i := strings.Index(rest, "@"); i >= 0 {
		parts.digest = rest[i+1:]
		rest = rest[:i]
		if strings.Contains(parts.digest, "@") || !reDigest.MatchString(parts.digest) {
			return imageParts{}, ErrInvalid
		}
	}
	lastSlash := strings.LastIndex(rest, "/")
	hadTag := false
	if i := strings.LastIndex(rest, ":"); i > lastSlash {
		parts.tag = rest[i+1:]
		rest = rest[:i]
		hadTag = true
	}
	parts.repo = rest
	if !reImageRepo.MatchString(parts.repo) {
		return imageParts{}, ErrInvalid
	}
	if hadTag && !reTag.MatchString(parts.tag) {
		return imageParts{}, ErrInvalid
	}
	return parts, nil
}

func (p Policy) checkImageRef(ref string, allowID bool) (imageParts, error) {
	if allowID && reImageIDRef.MatchString(ref) {
		hex := strings.TrimPrefix(ref, "sha256:")
		if idAllowed(p.imageIDs, hex) {
			return imageParts{imageID: ref}, nil
		}
		return imageParts{}, &InputError{Field: "image", Reason: "image id is not in the image allowlist", Err: ErrNotAllowed}
	}
	parts, err := parseImageRef(ref)
	if err != nil {
		return imageParts{}, &InputError{Field: "image", Reason: "invalid image reference", Err: ErrInvalid}
	}
	if !matchAny(p.imageRepos, parts.repo) {
		return imageParts{}, &InputError{Field: "image", Reason: "image repository is not in the image allowlist", Err: ErrNotAllowed}
	}
	return parts, nil
}

// checkImageTarget validates an image that docker will create or retag
// (commit/build): repository:tag with an explicit tag and no digest.
func (p Policy) checkImageTarget(ref string) (imageParts, error) {
	parts, err := parseImageRef(ref)
	if err != nil {
		return imageParts{}, &InputError{Field: "image", Reason: "invalid image reference", Err: ErrInvalid}
	}
	if parts.digest != "" {
		return imageParts{}, &InputError{Field: "image", Reason: "image target must not use a digest", Err: ErrInvalid}
	}
	if parts.tag == "" {
		return imageParts{}, &InputError{Field: "image", Reason: "image target must include an explicit tag", Err: ErrInvalid}
	}
	if !matchAny(p.imageRepos, parts.repo) {
		return imageParts{}, &InputError{Field: "image", Reason: "image repository is not in the image allowlist", Err: ErrNotAllowed}
	}
	return parts, nil
}

// --- path checks ----------------------------------------------------------

func isAbsPath(p string) bool {
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/")
}

func withinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func withinAnyRoot(roots []string, target string) bool {
	for _, root := range roots {
		if withinRoot(root, target) {
			return true
		}
	}
	return false
}

// checkHostPath validates a host path against the given allowlisted roots. It
// requires an absolute, comma-free, control-character-free path, checks
// lexical containment, resolves symlinks and re-checks containment on the
// resolved path, and returns the resolved path. Paths that do not exist are
// rejected (fail closed).
func (p Policy) checkHostPath(field string, roots []string, raw string) (string, error) {
	if raw == "" || len(raw) > 4096 || strings.ContainsAny(raw, "\x00\r\n,") {
		return "", &InputError{Field: field, Reason: "invalid host path", Err: ErrInvalid}
	}
	if !isAbsPath(raw) {
		return "", &InputError{Field: field, Reason: "host path must be absolute", Err: ErrInvalid}
	}
	clean := filepath.Clean(raw)
	if !withinAnyRoot(roots, clean) {
		return "", &InputError{Field: field, Reason: "host path is outside the allowlisted roots", Err: ErrNotAllowed}
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", &InputError{Field: field, Reason: "host path is not accessible", Err: ErrInvalid}
	}
	resolved = filepath.Clean(resolved)
	inside := false
	for _, root := range roots {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if withinRoot(filepath.Clean(resolvedRoot), resolved) {
			inside = true
			break
		}
	}
	if !inside {
		return "", &InputError{Field: field, Reason: "host path resolves outside the allowlisted roots", Err: ErrNotAllowed}
	}
	return resolved, nil
}

func checkContainerPath(field, raw string) error {
	if raw == "" || len(raw) > 255 || !reContainerPath.MatchString(raw) || path.Clean(raw) != raw {
		return &InputError{Field: field, Reason: "invalid container path", Err: ErrInvalid}
	}
	return nil
}

// validRelativePath reports whether p is a clean, relative slash path made of
// simple segments (used for the Dockerfile path inside a build context).
func validRelativePath(p string) bool {
	if p == "" || len(p) > 255 || strings.ContainsAny(p, " \t\r\n\x00\\,") || strings.HasPrefix(p, "/") {
		return false
	}
	if path.Clean(p) != p {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." || !rePathSegment.MatchString(seg) {
			return false
		}
	}
	return true
}

// --- scalar checks --------------------------------------------------------

func checkLabel(key, value string) error {
	if !reLabelKey.MatchString(key) {
		return &InputError{Field: "label", Reason: "invalid label key", Err: ErrInvalid}
	}
	if !reLabelValue.MatchString(value) {
		return &InputError{Field: "label", Reason: "invalid label value", Err: ErrInvalid}
	}
	return nil
}

func checkArgValue(field, arg string, maxLen int) error {
	if len(arg) > maxLen {
		return &InputError{Field: field, Reason: "value too long", Err: ErrInvalid}
	}
	for _, r := range arg {
		if r < 0x20 || r == 0x7f {
			return &InputError{Field: field, Reason: "value contains control characters", Err: ErrInvalid}
		}
	}
	return nil
}

func validateGrace(grace int) error {
	if grace < 0 || grace > MaxGraceSeconds {
		return &InputError{Field: "grace_seconds", Reason: "must be between 0 and 300", Err: ErrInvalid}
	}
	return nil
}

func validatedRestartPolicy(policy RestartPolicy) (string, error) {
	switch policy {
	case "":
		return "", nil
	case RestartNo, RestartOnFailure, RestartAlways, RestartUnlessStopped:
		return string(policy), nil
	default:
		return "", &InputError{Field: "restart_policy", Reason: "unsupported restart policy", Err: ErrInvalid}
	}
}
