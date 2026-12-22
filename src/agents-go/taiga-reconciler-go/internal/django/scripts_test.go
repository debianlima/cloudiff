package django

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// SHA-256 of the four raw string constants in taiga-reconciler.py v0.4.1
// (computed directly from the Python module before extraction).
var wantScriptSHA256 = map[Operation]string{
	OpReconcile: "fa8a75d888a9ee9735d9d960acd79a62388a4dbf652d94536a195ec3be205c75",
	OpGrant:     "97d956df757ddd8b976ae06e2bd177b3d9b941c35d929460d7dd59506e578e47",
	OpDelete:    "f2a7f870bf7e3d3021e9b3732a1f5124077d3c13264d143b4c3ad4563cf53640",
	OpSummary:   "bf83a3e1e022dfbc99020691fdf68c1a22b4a15ac0bf693e29745b84fe9a8f67",
}

func TestScriptsMatchPythonSHA256(t *testing.T) {
	if len(Operations()) != 4 {
		t.Fatalf("Operations = %v", Operations())
	}
	for _, op := range Operations() {
		script, ok := Script(op)
		if !ok {
			t.Fatalf("Script(%q) missing", op)
		}
		sum := sha256.Sum256([]byte(script))
		if got := hex.EncodeToString(sum[:]); got != wantScriptSHA256[op] {
			t.Errorf("%s sha256 = %s, want %s", op, got, wantScriptSHA256[op])
		}
		if !strings.HasPrefix(script, "\n") {
			t.Errorf("%s lost its leading newline from the Python raw string", op)
		}
	}
	if _, ok := Script(Operation("nope")); ok {
		t.Error("unknown operation returned a script")
	}
}
