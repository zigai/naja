package doctor

import (
	"context"
	"fmt"
	"io"

	"github.com/zigai/naja/term"
)

// FixSpec pairs an automatic repair function with a re-check function for one doctor check ID.
//
//exhaustruct:optional
type FixSpec struct {
	ID          string
	Action      string
	Destructive bool
	Apply       func(ctx context.Context) error
	Recheck     func(ctx context.Context) Check
}

// FixOptions configures automated doctor repairs executed by RunFixes.
//
//exhaustruct:optional
type FixOptions struct {
	Stdin          io.Reader
	Stderr         io.Writer
	Yes            bool
	Quiet          bool
	JSON           bool
	RecheckSkipped func(ctx context.Context, check Check) (Check, bool)
}

// RunFixes executes matching automatic repairs for warn/fail checks in r, prompts before
// destructive repairs using term.ConfirmContext, records FixResults, and updates affected checks.
func RunFixes(ctx context.Context, r *Report, specs []FixSpec, opts FixOptions) error {
	if r == nil || len(specs) == 0 {
		return nil
	}

	byID := indexFixSpecs(specs)
	repaired := make(map[string]bool)

	for i := range r.Checks {
		check := r.Checks[i]

		spec, ok := matchAutoFix(check, byID)
		if !ok {
			continue
		}

		res, updated, err := executeFix(ctx, check, spec, opts)
		if err != nil {
			return err
		}

		r.Fixes = append(r.Fixes, res)
		if updated != nil {
			r.Checks[i] = *updated
			if updated.Status != StatusFail && updated.Status != StatusSkip {
				repaired[check.ID] = true
			}
		} else if res.Result == "applied" {
			repaired[check.ID] = true
		}
	}

	if opts.RecheckSkipped != nil && len(repaired) > 0 {
		recheckSkippedChecks(ctx, r.Checks, repaired, opts.RecheckSkipped)
	}

	return nil
}

func recheckSkippedChecks(
	ctx context.Context,
	checks []Check,
	repaired map[string]bool,
	recheck func(ctx context.Context, check Check) (Check, bool),
) {
	lastAttemptedNeed := make([]string, len(checks))

	// Checks are ordered by group, so a dependent can precede its prerequisite.
	for range len(checks) {
		progress := false

		for i, c := range checks {
			if c.Status != StatusSkip || c.Needs == "" || !repaired[c.Needs] ||
				lastAttemptedNeed[i] == c.Needs {
				continue
			}

			lastAttemptedNeed[i] = c.Needs

			updated, ok := recheck(ctx, c)
			if !ok {
				continue
			}

			checks[i] = updated
			if updated.Status != StatusFail && updated.Status != StatusSkip && !repaired[c.ID] {
				repaired[c.ID] = true
				progress = true
			}
		}

		if !progress {
			return
		}
	}
}

func indexFixSpecs(specs []FixSpec) map[string]FixSpec {
	byID := make(map[string]FixSpec, len(specs))
	for _, spec := range specs {
		if spec.ID != "" && spec.Apply != nil {
			byID[spec.ID] = spec
		}
	}

	return byID
}

func matchAutoFix(check Check, byID map[string]FixSpec) (FixSpec, bool) {
	if check.Status != StatusWarn && check.Status != StatusFail {
		return FixSpec{}, false
	}

	if check.Fix == nil || !check.Fix.Automatic {
		return FixSpec{}, false
	}

	spec, ok := byID[check.ID]

	return spec, ok
}

func executeFix(
	ctx context.Context,
	check Check,
	spec FixSpec,
	opts FixOptions,
) (FixResult, *Check, error) {
	action := spec.Action
	if action == "" {
		action = check.Fix.Command
	}

	if spec.Destructive {
		if opts.JSON && !opts.Yes {
			return FixResult{}, nil, fmt.Errorf(
				"confirm repair for %s: %w",
				check.ID,
				term.ErrNonInteractiveConfirm,
			)
		}

		confirmed, err := term.ConfirmContext(
			ctx,
			opts.Stdin,
			opts.Stderr,
			fmt.Sprintf(
				"Apply repair for %s (%s)?",
				escapeTerminal(check.ID),
				escapeTerminal(action),
			),
			opts.Yes,
		)
		if err != nil {
			return FixResult{}, nil, fmt.Errorf("confirm repair for %s: %w", check.ID, err)
		}

		if !confirmed {
			return FixResult{ID: check.ID, Action: action, Result: "skipped"}, nil, nil
		}
	}

	if opts.Stderr != nil && !opts.Quiet && !opts.JSON {
		if action != "" {
			_, _ = fmt.Fprintf(
				opts.Stderr,
				"Fixing %s: %s...\n",
				escapeTerminal(check.ID),
				escapeTerminal(action),
			)
		} else {
			_, _ = fmt.Fprintf(opts.Stderr, "Fixing %s...\n", escapeTerminal(check.ID))
		}
	}

	if err := spec.Apply(ctx); err != nil {
		//nolint:nilerr // reason: per-fix failures are recorded in FixResult so other fixes continue
		return FixResult{ID: check.ID, Action: action, Result: "failed: " + err.Error()}, nil, nil
	}

	res := FixResult{ID: check.ID, Action: action, Result: "applied"}
	if spec.Recheck == nil {
		return res, nil, nil
	}

	rechecked := spec.Recheck(ctx)

	return res, &rechecked, nil
}
