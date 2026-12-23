package doctor_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zigai/naja/doctor"
	"github.com/zigai/naja/term"
)

func TestDoctorQuietNeedsHintAndRunFixes(t *testing.T) {
	t.Parallel()

	r := doctor.Report{
		Name:    "app",
		Version: "1.0.0",
		Checks: []doctor.Check{
			{ID: "install.path", Group: "Install", Status: doctor.StatusOK, Message: "clean"},
			{ID: "deps.git", Group: "Deps", Status: doctor.StatusInfo, Message: "git 2.49"},
			{ID: "net.api", Group: "Network", Status: doctor.StatusSkip, Needs: "auth.token"},
			{
				ID:      "cache.dir",
				Group:   "Cache",
				Status:  doctor.StatusFail,
				Message: "missing cache dir",
				Fix:     &doctor.Fix{Command: "mkdir -p ~/.cache/app", Automatic: true},
			},
		},
	}

	if got := r.AutoFixCount(); got != 1 {
		t.Fatalf("AutoFixCount() = %d, want 1", got)
	}

	var hintBuf bytes.Buffer
	if err := doctor.WriteFixHint(&hintBuf, r, "app"); err != nil {
		t.Fatalf("WriteFixHint error = %v", err)
	}

	if hintBuf.String() != "Run 'app doctor --fix' to apply 1 fix.\n" {
		t.Fatalf("hint = %q", hintBuf.String())
	}

	var quietBuf bytes.Buffer
	if err := doctor.RenderText(&quietBuf, r, doctor.RenderOptions{
		Color: new(false),
		TTY:   new(false),
		Quiet: true,
	}); err != nil {
		t.Fatalf("RenderText quiet error = %v", err)
	}

	quietOut := quietBuf.String()
	if strings.Contains(quietOut, "Install\n") || strings.Contains(quietOut, "Deps\n") {
		t.Fatalf("quiet mode should omit groups with only ok/info rows:\n%s", quietOut)
	}

	if !strings.Contains(quietOut, "needs auth.token") {
		t.Fatalf("expected synthesized needs message:\n%s", quietOut)
	}

	// Destructive fix refuses non-TTY without --yes with term.ErrNonInteractiveConfirm.
	err := doctor.RunFixes(t.Context(), &r, []doctor.FixSpec{{
		ID:          "cache.dir",
		Action:      "rebuild cache",
		Destructive: true,
		Apply:       func(context.Context) error { return nil },
	}}, doctor.FixOptions{
		Stdin:  strings.NewReader(""),
		Stderr: &bytes.Buffer{},
		Yes:    false,
	})
	if !errors.Is(err, term.ErrNonInteractiveConfirm) {
		t.Fatalf("destructive non-TTY fix err = %T (%v), want ErrNonInteractiveConfirm", err, err)
	}

	// With Yes=true, fix runs and recheck updates report status.
	applied := false

	err = doctor.RunFixes(t.Context(), &r, []doctor.FixSpec{{
		ID:          "cache.dir",
		Action:      "rebuild cache",
		Destructive: true,
		Apply: func(context.Context) error {
			applied = true
			return nil
		},
		Recheck: func(context.Context) doctor.Check {
			return doctor.Check{
				ID:      "cache.dir",
				Group:   "Cache",
				Status:  doctor.StatusOK,
				Message: "cache dir ready",
			}
		},
	}}, doctor.FixOptions{
		Stdin:  strings.NewReader(""),
		Stderr: &bytes.Buffer{},
		Yes:    true,
	})
	if err != nil {
		t.Fatalf("RunFixes(Yes=true) error = %v", err)
	}

	if !applied || doctor.ExitCode(r) != 0 {
		t.Fatalf("expected fix applied and exit code 0: applied=%v report=%+v", applied, r)
	}

	if len(r.Fixes) != 1 || r.Fixes[0].Result != "applied" {
		t.Fatalf("unexpected FixResults: %+v", r.Fixes)
	}
}

func TestRunFixesStderrProgressSanitizedAndContextCanceled(t *testing.T) {
	t.Parallel()

	t.Run("emits sanitized Fixing progress to stderr before Apply", func(t *testing.T) {
		t.Parallel()

		r := doctor.Report{
			Checks: []doctor.Check{
				{
					ID:     "cache.dir\x1b[31m",
					Group:  "Cache",
					Status: doctor.StatusFail,
					Fix:    &doctor.Fix{Command: "mkdir -p /tmp/x", Automatic: true},
				},
				{
					ID:     "cache.perm",
					Group:  "Cache",
					Status: doctor.StatusWarn,
					Fix:    &doctor.Fix{Command: "chmod 700 /tmp/x", Automatic: true},
				},
			},
		}

		var stderr bytes.Buffer

		var events []string

		err := doctor.RunFixes(t.Context(), &r, []doctor.FixSpec{
			{
				ID:     "cache.dir\x1b[31m",
				Action: "create\ndir\x1b[2J",
				Apply: func(context.Context) error {
					events = append(events, "apply:1:"+stderr.String())
					return nil
				},
			},
			{
				ID:     "cache.perm",
				Action: "fix permissions",
				Apply: func(context.Context) error {
					return errors.New("permission denied")
				},
			},
		}, doctor.FixOptions{
			Stdin:  strings.NewReader(""),
			Stderr: &stderr,
			Yes:    true,
		})
		if err != nil {
			t.Fatalf("RunFixes error = %v", err)
		}

		if len(events) != 1 ||
			!strings.Contains(events[0], `Fixing cache.dir\x1b[31m: create\ndir\x1b[2J...`) {
			t.Fatalf("expected stderr progress before Apply, got %v", events)
		}

		wantOut := "Fixing cache.dir\\x1b[31m: create\\ndir\\x1b[2J...\n" +
			"Fixing cache.perm: fix permissions...\n"
		if stderr.String() != wantOut {
			t.Fatalf("stderr = %q, want %q", stderr.String(), wantOut)
		}

		if len(r.Fixes) != 2 || r.Fixes[1].Result != "failed: permission denied" {
			t.Fatalf("unexpected Fixes: %+v", r.Fixes)
		}
	})

	t.Run("destructive fix honors context cancellation via ConfirmContext", func(t *testing.T) {
		t.Parallel()

		r := doctor.Report{
			Checks: []doctor.Check{{
				ID:     "state.reset",
				Group:  "State",
				Status: doctor.StatusFail,
				Fix:    &doctor.Fix{Command: "rm -rf state", Automatic: true},
			}},
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		applied := false

		err := doctor.RunFixes(ctx, &r, []doctor.FixSpec{{
			ID:          "state.reset",
			Action:      "reset state",
			Destructive: true,
			Apply: func(context.Context) error {
				applied = true
				return nil
			},
		}}, doctor.FixOptions{
			Stdin:  strings.NewReader(""),
			Stderr: &bytes.Buffer{},
			Yes:    true,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}

		if applied {
			t.Fatal("Apply must not run when context is canceled")
		}
	})
}

func TestRunFixesRechecksSkippedChecksTransitively(t *testing.T) {
	t.Parallel()

	// Dependents sort ahead of their prerequisites, as canonical group order can do.
	r := doctor.Report{
		Checks: []doctor.Check{
			{ID: "config.validate", Status: doctor.StatusSkip, Needs: "state.schema"},
			{ID: "state.schema", Status: doctor.StatusSkip, Needs: "state.dir"},
			{
				ID:     "state.dir",
				Status: doctor.StatusFail,
				Fix:    &doctor.Fix{Command: "mkdir state", Automatic: true},
			},
		},
	}

	err := doctor.RunFixes(t.Context(), &r, []doctor.FixSpec{{
		ID:    "state.dir",
		Apply: func(context.Context) error { return nil },
	}}, doctor.FixOptions{
		Quiet: true,
		RecheckSkipped: func(_ context.Context, c doctor.Check) (doctor.Check, bool) {
			return doctor.Check{ID: c.ID, Status: doctor.StatusOK}, true
		},
	})
	if err != nil {
		t.Fatalf("RunFixes error = %v", err)
	}

	for _, c := range r.Checks[:2] {
		if c.Status != doctor.StatusOK {
			t.Errorf("%s status = %v, want ok", c.ID, c.Status)
		}
	}
}

func TestRunFixesRechecksStillSkippedCheckOnce(t *testing.T) {
	t.Parallel()

	r := doctor.Report{
		Checks: []doctor.Check{
			{ID: "net.api", Status: doctor.StatusSkip, Needs: "state.dir"},
			{ID: "state.schema", Status: doctor.StatusSkip, Needs: "state.dir"},
			{
				ID:     "state.dir",
				Status: doctor.StatusFail,
				Fix:    &doctor.Fix{Command: "mkdir state", Automatic: true},
			},
		},
	}
	calls := make(map[string]int)

	err := doctor.RunFixes(t.Context(), &r, []doctor.FixSpec{{
		ID:    "state.dir",
		Apply: func(context.Context) error { return nil },
	}}, doctor.FixOptions{
		Quiet: true,
		RecheckSkipped: func(_ context.Context, c doctor.Check) (doctor.Check, bool) {
			calls[c.ID]++
			if c.ID == "state.schema" {
				c.Status = doctor.StatusOK
			}

			return c, true
		},
	})
	if err != nil {
		t.Fatalf("RunFixes error = %v", err)
	}

	if calls["net.api"] != 1 || calls["state.schema"] != 1 {
		t.Fatalf("recheck calls = %v, want one per skipped check", calls)
	}
}
