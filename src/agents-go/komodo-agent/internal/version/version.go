// Package version carries build-time identity for the komodo-agent binary.
package version

// Values are overridable with:
//
//	go build -ldflags "-X cloudiff.local/agents/komodo-agent/internal/version.Version=..."
var (
	// Version is the agent release version.
	Version = "1.0.0-dev"
	// Contract is the frozen wire-contract identifier served in /health.
	Contract = "komodo-agent/1"
	// Commit is the source revision, when known.
	Commit = "unknown"
)
