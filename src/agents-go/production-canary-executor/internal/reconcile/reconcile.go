// Package reconcile repairs the only durable side effect the canary executor
// cannot transact: the Docker network alias.
//
// A deploy is create -> connect -> start -> smoke -> move alias -> write ledger.
// The ledger write is atomic, but the alias move is not, so a SIGKILL between
// the alias connect and the ledger commit leaves a container holding
// `cloudif-prod-canary` that the ledger does not know about. Docker happily
// gives the same alias to several containers (DNS round-robin), so a later
// deploy of a different execution_id would not remove the stale holder: the
// alias would answer from two releases.
//
// The reconciler compares the ledger with the live containers that carry this
// executor's labels and produces a plan:
//
//   - the ledger-current container must run and hold the alias (reconnect it);
//   - any other container holding the production alias loses the alias;
//   - labeled containers that are not in the ledger are orphans and are
//     removed once they are older than the age floor.
//
// Safety rules, in order:
//
//  1. An empty ledger means "not exported yet" (or a deleted document), never
//     "every container is an orphan": no destructive action is planned.
//  2. A missing or stopped current container, or a ledger without a current
//     release, is reported but never "fixed" by moving the alias somewhere.
//  3. Only containers carrying both org.cloudiff.kind=production-canary and
//     org.cloudiff.managed-by=cloudiff-production-canary-executor are touched.
//  4. Dry-run is the default; Apply must be requested explicitly.
package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"cloudiff.local/production-canary-executor/internal/engine"
	"cloudiff.local/production-canary-executor/internal/logging"
	"cloudiff.local/production-canary-executor/internal/state"
)

// Kinds of action the plan can carry.
const (
	KindAttachCurrent       = "attach_current_alias"
	KindRemoveStaleAlias    = "remove_stale_alias"
	KindRemoveOrphan        = "remove_orphan_container"
	KindSkipYoungOrphan     = "skip_orphan_too_young"
	KindReportMissing       = "current_container_missing"
	KindReportStopped       = "current_container_stopped"
	KindReportEmptyLedger   = "empty_ledger_no_actions"
	KindReportNoCurrent     = "no_current_release_no_actions"
	KindReportInspectFailed = "inspect_failed"
)

// Options tune the plan. The zero value is safe: it uses the production network
// and alias, and no destructive action ever happens without Apply.
type Options struct {
	Network string
	Alias   string
	// MinAge protects a container that could belong to an in-flight deploy.
	// The executor is a single writer, so the reconciler normally runs before
	// the service accepts requests; the floor is a second line of defence.
	MinAge time.Duration
	Now    time.Time
}

func (o Options) withDefaults() Options {
	if o.Network == "" {
		o.Network = "cloudif-production-canary"
	}
	if o.Alias == "" {
		o.Alias = "cloudif-prod-canary"
	}
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	return o
}

// Action is one planned repair. Destructive actions are the ones that change
// the live Docker state (alias movement or container removal).
type Action struct {
	Kind        string `json:"kind"`
	Container   string `json:"container,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Attached    bool   `json:"attached,omitempty"`
	AgeSeconds  int64  `json:"age_seconds,omitempty"`
	Destructive bool   `json:"destructive"`
}

// Plan is the complete, deterministic reconciliation proposal.
type Plan struct {
	Status       string   `json:"status"`
	Network      string   `json:"network"`
	Alias        string   `json:"alias"`
	Current      string   `json:"current,omitempty"`
	AliasHolders []string `json:"alias_holders"`
	Actions      []Action `json:"actions"`
}

// HasDestructive reports whether Apply would change live state.
func (p Plan) HasDestructive() bool {
	for _, a := range p.Actions {
		if a.Destructive {
			return true
		}
	}
	return false
}

// Build compares the ledger with the inspected containers. containers must be
// the ones returned by the label filter described in the package comment.
func Build(snap state.Snapshot, containers []engine.ContainerInfo, opts Options) Plan {
	opts = opts.withDefaults()
	plan := Plan{
		Status:       "ok",
		Network:      opts.Network,
		Alias:        opts.Alias,
		AliasHolders: []string{},
		Actions:      []Action{},
	}
	current := snap.Current()
	if current != nil {
		plan.Current = current.ContainerName
	}

	byName := make(map[string]engine.ContainerInfo, len(containers))
	for _, c := range containers {
		name := normalizeName(c.Name)
		if name == "" {
			continue
		}
		// Defence in depth: the list filter already selects the labels, but an
		// inspect is authoritative. A container that is not clearly ours is
		// never planned for alias movement or removal.
		if !managed(c.Labels) {
			continue
		}
		byName[name] = c
		if hasAlias(c, opts.Network, opts.Alias) {
			plan.AliasHolders = append(plan.AliasHolders, name)
		}
	}
	sort.Strings(plan.AliasHolders)

	// Rule 1: an empty ledger is never a reason to delete anything.
	if len(snap.Releases) == 0 {
		plan.Status = "empty_ledger"
		plan.Actions = append(plan.Actions, Action{
			Kind:   KindReportEmptyLedger,
			Detail: fmt.Sprintf("ledger has no releases; refusing to remove or re-alias the %d labeled container(s) or the %d alias holder(s)", len(byName), len(plan.AliasHolders)),
		})
		return plan
	}
	// Rule 2: an inconsistent current release is reported, never repaired by
	// moving the production alias onto a guess.
	if current == nil {
		plan.Status = "no_current"
		plan.Actions = append(plan.Actions, Action{
			Kind:   KindReportNoCurrent,
			Detail: "ledger has no current_release_id; refusing to move the alias",
		})
		return plan
	}

	known := make(map[string]struct{}, len(snap.Releases))
	for _, r := range snap.Releases {
		known[r.ContainerName] = struct{}{}
	}

	cur, curLive := byName[current.ContainerName]
	switch {
	case !curLive:
		plan.Status = "current_missing"
		plan.Actions = append(plan.Actions, Action{
			Kind:        KindReportMissing,
			Container:   current.ContainerName,
			Detail:      "the ledger-current container does not exist; refusing to move the alias",
			Destructive: false,
		})
		return plan
	case !cur.Running:
		plan.Status = "current_stopped"
		plan.Actions = append(plan.Actions, Action{
			Kind:      KindReportStopped,
			Container: current.ContainerName,
			Detail:    "the ledger-current container is not running; refusing to move the alias",
		})
		return plan
	}

	// The current release must hold the alias.
	if !hasAlias(cur, opts.Network, opts.Alias) {
		_, attached := cur.Networks[opts.Network]
		plan.Actions = append(plan.Actions, Action{
			Kind:        KindAttachCurrent,
			Container:   current.ContainerName,
			Detail:      "ledger-current container is running but does not hold the production alias",
			Attached:    attached,
			Destructive: true,
		})
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		if name == current.ContainerName {
			continue
		}
		c := byName[name]
		_, inLedger := known[name]
		has := hasAlias(c, opts.Network, opts.Alias)
		age := time.Duration(0)
		if !c.CreatedAt.IsZero() {
			age = opts.Now.Sub(c.CreatedAt)
			if age < 0 {
				age = 0
			}
		}
		if !inLedger {
			// Orphan from a killed or failed deploy. Removing the container also
			// removes any alias it holds, so no separate alias action is needed.
			if opts.MinAge > 0 && age < opts.MinAge {
				plan.Actions = append(plan.Actions, Action{
					Kind:       KindSkipYoungOrphan,
					Container:  name,
					Detail:     fmt.Sprintf("orphan is younger than %s; left for the next run", opts.MinAge),
					AgeSeconds: int64(age.Seconds()),
				})
				continue
			}
			detail := "container is labeled production-canary but absent from the ledger"
			if has {
				detail += " and holds the production alias"
			}
			plan.Actions = append(plan.Actions, Action{
				Kind:        KindRemoveOrphan,
				Container:   name,
				Detail:      detail,
				AgeSeconds:  int64(age.Seconds()),
				Destructive: true,
			})
			continue
		}
		// A known standby/release that somehow regained the alias.
		if has {
			plan.Actions = append(plan.Actions, Action{
				Kind:        KindRemoveStaleAlias,
				Container:   name,
				Detail:      "release is in the ledger but is not current, yet holds the production alias",
				Attached:    true,
				Destructive: true,
			})
		}
	}
	return plan
}

// Result is the outcome of Apply.
type Result struct {
	Applied []Action `json:"applied"`
	Errors  []string `json:"errors,omitempty"`
}

// Apply executes a plan. The ledger-current alias repair always runs before any
// removal of an alias holder or container, so the repair never leaves zero
// holders at any point. Every step is independent: one failure is recorded and
// the rest of the plan still runs, except that if the current release could not
// be re-attached the reconciler refuses to take the alias away from any other
// container (that container may be the only working holder).
func Apply(ctx context.Context, eng engine.Engine, plan Plan, logger *slog.Logger) Result {
	if logger == nil {
		logger = slog.Default()
	}
	res := Result{Applied: []Action{}}
	ordered := append([]Action(nil), plan.Actions...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return rank(ordered[i].Kind) < rank(ordered[j].Kind)
	})
	aliasRepairFailed := false
	for _, a := range ordered {
		if !a.Destructive {
			continue
		}
		// If the ledger-current release could not be re-attached, any aliased
		// container (known standby or orphan) may be the only holder left.
		// Never strip the production alias from it -- that would turn a failed
		// repair into a production outage.
		if aliasRepairFailed && (a.Kind == KindRemoveStaleAlias || a.Kind == KindRemoveOrphan) {
			msg := fmt.Sprintf("%s %s skipped: current alias repair failed", a.Kind, a.Container)
			res.Errors = append(res.Errors, msg)
			logger.Error("reconcile_action_skipped", "kind", a.Kind, "container", a.Container, "reason", "current_alias_repair_failed")
			continue
		}
		if err := applyOne(ctx, eng, plan, a); err != nil {
			msg := fmt.Sprintf("%s %s: %v", a.Kind, a.Container, err)
			res.Errors = append(res.Errors, logging.Redact(msg))
			logger.Error("reconcile_action_failed", "kind", a.Kind, "container", a.Container, "error", logging.Redact(err.Error()))
			if a.Kind == KindAttachCurrent {
				aliasRepairFailed = true
			}
			continue
		}
		logger.Info("reconcile_action_applied", "kind", a.Kind, "container", a.Container)
		res.Applied = append(res.Applied, a)
	}
	if res.Errors == nil {
		res.Errors = []string{}
	}
	return res
}

func applyOne(ctx context.Context, eng engine.Engine, plan Plan, a Action) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch a.Kind {
	case KindAttachCurrent:
		if a.Attached {
			if err := eng.NetworkDisconnect(cctx, plan.Network, a.Container); err != nil {
				return fmt.Errorf("disconnect before re-attach: %w", err)
			}
		}
		if err := eng.NetworkConnect(cctx, plan.Network, a.Container, []string{plan.Alias}); err != nil {
			if a.Attached {
				// Best effort: do not leave the ledger-current container off
				// the canary network when the alias reconnect fails.
				if rerr := eng.NetworkConnect(cctx, plan.Network, a.Container, nil); rerr != nil {
					return fmt.Errorf("connect with alias: %v; restore attachment: %w", err, rerr)
				}
			}
			return err
		}
		return nil
	case KindRemoveStaleAlias:
		if a.Attached {
			if err := eng.NetworkDisconnect(cctx, plan.Network, a.Container); err != nil {
				return fmt.Errorf("disconnect: %w", err)
			}
		}
		return eng.NetworkConnect(cctx, plan.Network, a.Container, nil)
	case KindRemoveOrphan:
		return eng.ContainerRemove(cctx, a.Container, true)
	default:
		return nil
	}
}

func rank(kind string) int {
	switch kind {
	case KindAttachCurrent:
		return 0
	case KindRemoveStaleAlias:
		return 1
	case KindRemoveOrphan:
		return 2
	default:
		return 3
	}
}

func normalizeName(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

func managed(labels map[string]string) bool {
	want := Labels()
	for k, v := range want {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func hasAlias(c engine.ContainerInfo, network, alias string) bool {
	ep, ok := c.Networks[network]
	if !ok {
		return false
	}
	for _, a := range ep.Aliases {
		if a == alias {
			return true
		}
	}
	return false
}

// Labels are the filter used to find this executor's containers.
func Labels() map[string]string {
	return map[string]string{
		"org.cloudiff.kind":       "production-canary",
		"org.cloudiff.managed-by": "cloudiff-production-canary-executor",
	}
}
