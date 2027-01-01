package shadow

import (
	"testing"
	"time"
)

func TestOpenLedgerExposesLastRunID(t *testing.T) {
	path := t.TempDir() + "/ledger.jsonl"
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("open fresh ledger: %v", err)
	}
	if got := ledger.LastRunID(); got != "" {
		t.Fatalf("fresh ledger run id = %q, want empty", got)
	}
	if err := ledger.Append(Sample{
		At:     time.Now().UTC(),
		RunID:  "run-soak-1",
		Pass:   true,
		Checks: []Check{{Name: "probe", Pass: true}},
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	reopened, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	if got := reopened.LastRunID(); got != "run-soak-1" {
		t.Fatalf("reopened ledger run id = %q, want run-soak-1", got)
	}
}
