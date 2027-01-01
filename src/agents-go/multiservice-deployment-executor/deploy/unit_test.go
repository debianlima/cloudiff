package deploy

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHardenedUnitContract pins the properties the cutover and rollback runbook
// depends on. It does not replace `systemd-analyze verify` on the host (G7/G9),
// but it catches accidental regressions in the side-by-side unit locally.
func TestHardenedUnitContract(t *testing.T) {
	raw, err := os.ReadFile("cloudif-multiservice-deployment-executor-go.service")
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if strings.Contains(string(raw), "\r") {
		t.Fatal("unit file must use LF line endings")
	}
	text := string(raw)
	lines := strings.Split(text, "\n")

	requireLine := func(want string) {
		t.Helper()
		for _, line := range lines {
			if strings.TrimSpace(line) == want {
				return
			}
		}
		t.Fatalf("unit missing line %q", want)
	}
	requirePrefix := func(prefix string) string {
		t.Helper()
		for _, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), prefix) {
				return strings.TrimSpace(line)
			}
		}
		t.Fatalf("unit missing line with prefix %q", prefix)
		return ""
	}

	// Side-by-side rollback and identity of the service.
	requireLine("Conflicts=cloudif-multiservice-deployment-executor.service")
	requireLine("User=cloudiff-exec")
	requireLine("Group=cloudiff-exec")
	requireLine("SupplementaryGroups=docker")
	requireLine("EnvironmentFile=/etc/cloudif/multiservice-deployment-executor.env")
	requireLine("Restart=on-failure")
	requireLine("StartLimitIntervalSec=0")
	requireLine("After=network-online.target docker.service")
	requireLine("Wants=network-online.target docker.service")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "Requires=docker.service") {
			t.Fatal("unit must not require docker.service without a restart loop")
		}
	}

	// ExecStart points at the pointer created by CUTOVER.md §4.3.
	requireLine("ExecStart=/srv/cloudif/app-pointers/multiservice-deployment-executor-go/bin/multiservice-deployment-executor")
	preStart := requirePrefix("ExecStartPre=")
	if !strings.Contains(preStart, "docker version") || !strings.Contains(preStart, "seq 1 60") {
		t.Fatalf("ExecStartPre must wait boundedly for Docker: %q", preStart)
	}

	// /run is tmpfs: RuntimeDirectory creates it before ProtectSystem=strict.
	requireLine("RuntimeDirectory=cloudif-multiservice-deployment")
	requireLine("RuntimeDirectoryMode=0700")
	rw := requirePrefix("ReadWritePaths=")
	for _, path := range []string{
		"/var/lib/cloudif/multiservice-deployment-executor",
		"/run/cloudif-multiservice-deployment",
	} {
		if !strings.Contains(rw, path) {
			t.Fatalf("ReadWritePaths missing %s: %q", path, rw)
		}
	}

	// Shutdown budget: systemd must give the process its 30 s grace period.
	stopLine := requirePrefix("TimeoutStopSec=")
	stop, err := time.ParseDuration(strings.TrimPrefix(stopLine, "TimeoutStopSec="))
	if err != nil {
		t.Fatalf("TimeoutStopSec: %v", err)
	}
	if stop < 30*time.Second {
		t.Fatalf("TimeoutStopSec=%s is shorter than the 30s graceful shutdown", stop)
	}

	// Hardening and source restriction.
	requireLine("NoNewPrivileges=true")
	requireLine("ProtectSystem=strict")
	requireLine("ProtectHome=true")
	requireLine("PrivateTmp=true")
	requireLine("MemoryDenyWriteExecute=true")
	requireLine("CapabilityBoundingSet=")
	requireLine("AmbientCapabilities=")
	requireLine("IPAddressDeny=any")
	for _, allowed := range []string{
		"IPAddressAllow=10.62.92.7/32",
		"IPAddressAllow=10.62.91.2/32",
		"IPAddressAllow=10.62.90.20/32", // shared Postgres when STATE_DSN is set
		"IPAddressAllow=127.0.0.0/8",
	} {
		requireLine(allowed)
	}

	// MemoryMax/TasksMax are resource bounds; keep them positive.
	for _, prefix := range []string{"MemoryMax=", "TasksMax="} {
		line := requirePrefix(prefix)
		value := strings.TrimPrefix(line, prefix)
		value = strings.TrimSuffix(value, "M")
		if n, err := strconv.Atoi(value); err != nil || n <= 0 {
			t.Fatalf("%s has invalid value %q", prefix, line)
		}
	}
}
