// Package django embeds the four Django scripts of the Python original and
// executes them through `docker exec -i <container> /opt/venv/bin/python
// /taiga-back/manage.py shell -c <script>`.
package django

import "embed"

// Operations are the four Python operations that run inside taiga-back.
type Operation string

const (
	OpReconcile Operation = "reconcile"
	OpGrant     Operation = "grant"
	OpDelete    Operation = "delete"
	OpSummary   Operation = "summary"
)

//go:embed scripts/*.py
var scriptFS embed.FS

var scriptFiles = map[Operation]string{
	OpReconcile: "scripts/reconcile.py",
	OpGrant:     "scripts/grant_access.py",
	OpDelete:    "scripts/delete_project.py",
	OpSummary:   "scripts/project_summary.py",
}

// Operations returns the supported operations in a stable order.
func Operations() []Operation {
	return []Operation{OpReconcile, OpGrant, OpDelete, OpSummary}
}

// Script returns the exact Django script for an operation. The scripts are
// copies of DJANGO, DJANGO_GRANT_ACCESS, DJANGO_DELETE and DJANGO_SUMMARY
// from taiga-reconciler.py (v0.4.1).
func Script(op Operation) (string, bool) {
	name, ok := scriptFiles[op]
	if !ok {
		return "", false
	}
	b, err := scriptFS.ReadFile(name)
	if err != nil {
		return "", false
	}
	return string(b), true
}
