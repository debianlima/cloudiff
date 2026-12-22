// Package version carries build identity for the executor.
//
// Values are overridable at link time:
//
//	go build -ldflags "-X cloudiff.local/production-canary-executor/internal/version.Version=1.2.3 ..."
package version

// ServiceName is the wire name reported by GET /health. It is part of the
// contract with the Python executor and must not change.
const ServiceName = "production-canary-executor"

// Build metadata. Defaults are valid for a plain `go build`.
var (
	Version = "0.1.0"
	Commit  = "dev"
	Date    = "unknown"
)
