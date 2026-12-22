package doctor

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	// GroupInstall is the canonical group name for executable/install checks.
	GroupInstall = "Install"
	// GroupConfig is the canonical group name for configuration checks.
	GroupConfig = "Config"
	// GroupDependencies is the canonical group name for external dependency checks.
	GroupDependencies = "Dependencies"
	// GroupAuth is the canonical group name for authentication/credential checks.
	GroupAuth = "Auth"
	// GroupState is the canonical group name for local state/cache/data/log checks.
	GroupState = "State"
	// GroupNetwork is the canonical group name for network reachability checks.
	GroupNetwork = "Network"
	// GroupSmoke is the canonical group name for end-to-end smoke checks.
	GroupSmoke = "Smoke"
)

const (
	rankInstall = iota
	rankConfig
	rankDependencies
	rankAuth
	rankState
	rankNetwork
	rankSmoke
	rankCustom
)

const (
	dfsUnvisited uint8 = iota
	dfsVisiting
	dfsDone
)

// CheckSpec describes a registered doctor check with optional prerequisites, network flag, and
// applicability predicate.
//
//exhaustruct:optional
type CheckSpec struct {
	ID      string
	Group   string
	Needs   []string
	Network bool
	Enabled func(ctx context.Context) bool
	Run     func(ctx context.Context) (Check, error)
}

// RunOptions configures execution of a [Runner].
//
//exhaustruct:optional
type RunOptions struct {
	Offline bool
}

// Runner executes registered [CheckSpec] entries with prerequisite resolution, --offline
// skipping, per-check error/panic isolation, and canonical group ordering.
type Runner struct {
	mu    sync.Mutex
	specs []CheckSpec
}

// NewRunner constructs a [Runner] pre-populated with specs.
func NewRunner(specs ...CheckSpec) *Runner {
	r := &Runner{
		mu:    sync.Mutex{},
		specs: nil,
	}
	r.Add(specs...)

	return r
}

// Add appends check specifications to r.
func (r *Runner) Add(specs ...CheckSpec) {
	if len(specs) == 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, spec := range specs {
		cloned := spec
		cloned.Needs = slices.Clone(spec.Needs)
		r.specs = append(r.specs, cloned)
	}
}

// Run evaluates all enabled checks, resolving cross-group Needs prerequisites, isolating errors
// and panics per check, and returning checks sorted stably by canonical group order.
func (r *Runner) Run(ctx context.Context, opts RunOptions) []Check {
	r.mu.Lock()
	allSpecs := slices.Clone(r.specs)
	r.mu.Unlock()

	enabled := make([]CheckSpec, 0, len(allSpecs))
	for _, spec := range allSpecs {
		if spec.Enabled != nil && !spec.Enabled(ctx) {
			continue
		}

		enabled = append(enabled, spec)
	}

	if len(enabled) == 0 {
		return []Check{}
	}

	eval := newRunEvaluator(enabled, opts)
	for i := range enabled {
		eval.eval(ctx, i)
	}

	sortChecksByGroup(eval.results)

	return eval.results
}

type runEvaluator struct {
	opts    RunOptions
	enabled []CheckSpec
	byID    map[string]int
	states  []uint8
	results []Check
}

func newRunEvaluator(enabled []CheckSpec, opts RunOptions) *runEvaluator {
	byID := make(map[string]int, len(enabled))
	for i, spec := range enabled {
		if spec.ID != "" {
			if _, exists := byID[spec.ID]; !exists {
				byID[spec.ID] = i
			}
		}
	}

	return &runEvaluator{
		opts:    opts,
		enabled: enabled,
		byID:    byID,
		states:  make([]uint8, len(enabled)),
		results: make([]Check, len(enabled)),
	}
}

func (e *runEvaluator) eval(ctx context.Context, idx int) string {
	if e.states[idx] == dfsDone {
		return ""
	}

	if e.states[idx] == dfsVisiting {
		return e.enabled[idx].ID
	}

	e.states[idx] = dfsVisiting
	spec := e.enabled[idx]

	if e.opts.Offline && spec.Network {
		e.finish(idx, Check{
			ID:      spec.ID,
			Group:   spec.Group,
			Status:  StatusSkip,
			Message: "--offline",
		})

		return ""
	}

	if skipOrFail, cycleRoot, handled := e.resolveNeeds(ctx, spec); handled {
		e.finish(idx, skipOrFail)
		return cycleRoot
	}

	e.finish(idx, runIsolatedCheck(ctx, spec))

	return ""
}

func (e *runEvaluator) resolveNeeds(ctx context.Context, spec CheckSpec) (Check, string, bool) {
	for _, reqID := range spec.Needs {
		if reqID == "" {
			continue
		}

		depIdx, exists := e.byID[reqID]
		if !exists {
			return Check{
				ID:      spec.ID,
				Group:   spec.Group,
				Status:  StatusSkip,
				Needs:   reqID,
				Message: "needs " + reqID,
			}, "", true
		}

		if e.states[depIdx] == dfsVisiting {
			return cycleCheck(spec), propagateCycleRoot(spec.ID, reqID), true
		}

		if cycleRoot := e.eval(ctx, depIdx); cycleRoot != "" {
			return cycleCheck(spec), propagateCycleRoot(spec.ID, cycleRoot), true
		}

		depStatus := e.results[depIdx].Status
		if depStatus == StatusFail || depStatus == StatusSkip {
			return Check{
				ID:      spec.ID,
				Group:   spec.Group,
				Status:  StatusSkip,
				Needs:   reqID,
				Message: "needs " + reqID,
			}, "", true
		}
	}

	return Check{}, "", false
}

func (e *runEvaluator) finish(idx int, c Check) {
	e.results[idx] = c
	e.states[idx] = dfsDone
}

func cycleCheck(spec CheckSpec) Check {
	return Check{
		ID:      spec.ID,
		Group:   spec.Group,
		Status:  StatusFail,
		Message: "dependency cycle detected",
		Fix:     &Fix{Manual: "Break the circular Needs dependency in doctor check registration"},
	}
}

func propagateCycleRoot(currentID string, rootID string) string {
	if rootID == currentID {
		return ""
	}

	return rootID
}

func runIsolatedCheck(ctx context.Context, spec CheckSpec) Check {
	if spec.Run == nil {
		return Check{
			ID:      spec.ID,
			Group:   spec.Group,
			Status:  StatusFail,
			Message: "check function is nil",
			Fix:     &Fix{Manual: "Configure a non-nil Run function for check " + spec.ID},
		}
	}

	var (
		res Check
		err error
	)

	func() {
		defer func() {
			if rec := recover(); rec != nil {
				res = Check{
					ID:      spec.ID,
					Group:   spec.Group,
					Status:  StatusFail,
					Message: fmt.Sprintf("check panicked: %v", rec),
					Fix: &Fix{
						Manual: "Inspect the diagnostic check implementation for " + spec.ID,
					},
				}
				err = nil
			}
		}()

		res, err = spec.Run(ctx)
	}()

	if err != nil {
		return Check{
			ID:      spec.ID,
			Group:   spec.Group,
			Status:  StatusFail,
			Message: err.Error(),
			Fix:     &Fix{Manual: "Resolve the error reported by check " + spec.ID},
		}
	}

	if res.ID == "" {
		res.ID = spec.ID
	}

	if res.Group == "" {
		res.Group = spec.Group
	}

	return res
}

func sortChecksByGroup(checks []Check) {
	groupOrder := make(map[string]int, len(checks))
	for i, c := range checks {
		if _, exists := groupOrder[c.Group]; !exists {
			groupOrder[c.Group] = i
		}
	}

	slices.SortStableFunc(checks, func(a Check, b Check) int {
		if ra, rb := groupRank(a.Group), groupRank(b.Group); ra != rb {
			return cmp.Compare(ra, rb)
		}

		return cmp.Compare(groupOrder[a.Group], groupOrder[b.Group])
	})
}

func groupRank(group string) int {
	switch strings.ToLower(strings.TrimSpace(group)) {
	case "install":
		return rankInstall
	case "config":
		return rankConfig
	case "dependencies", "deps":
		return rankDependencies
	case "auth":
		return rankAuth
	case "state", "local state", "cache", "data", "logs":
		return rankState
	case "network":
		return rankNetwork
	case "smoke":
		return rankSmoke
	default:
		return rankCustom
	}
}
