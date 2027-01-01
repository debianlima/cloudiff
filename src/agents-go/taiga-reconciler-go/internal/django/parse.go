package django

import (
	"strings"

	"cloudiff.local/agents/taiga-reconciler/internal/py"
)

// ParseResponse mirrors the Python response extraction shared by all four
// operations:
//
//	lines = [x for x in p.stdout.splitlines() if x.strip().startswith('{')]
//	if not lines: return invalid_django_response
//	try: return json.loads(lines[-1])
//	except Exception: return invalid_json_response
//
// It returns the decoded object, or an error code ("invalid_django_response"
// or "invalid_json_response") when the output is unusable.
func ParseResponse(stdout []byte) (map[string]any, string) {
	lines := py.SplitLines(string(stdout))
	last := ""
	found := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			last = line
			found = true
		}
	}
	if !found {
		return nil, "invalid_django_response"
	}
	v, err := py.DecodeJSON([]byte(last))
	if err != nil {
		return nil, "invalid_json_response"
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, "invalid_json_response"
	}
	return obj, ""
}
