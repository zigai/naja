package naja_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/doctor"
)

func TestNewDoctorCommandValidationFixesAndInheritedJSON(t *testing.T) {
	t.Parallel()

	var globalJSON bool

	buildRoot := func(failCheck bool) *cobra.Command {
		globalJSON = false
		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.PersistentFlags().BoolVar(&globalJSON, "json", false, "Emit JSON")

		docCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			AppName:        "app",
			SupportFix:     true,
			SupportOffline: true,
			JSONFlag:       &globalJSON,
			Collect: func(_ context.Context, _ *cobra.Command, _ naja.DoctorRunOptions) (doctor.Report, error) {
				status := doctor.StatusOK
				if failCheck {
					status = doctor.StatusFail
				}

				return doctor.Report{
					Name:    "app",
					Version: "1.0.0",
					Checks: []doctor.Check{{
						ID:      "cache.dir",
						Group:   "Cache",
						Status:  status,
						Message: "cache check",
						Fix:     &doctor.Fix{Command: "mkdir -p ~/.cache/app", Automatic: true},
					}},
				}, nil
			},
			Fixes: func(
				_ context.Context,
				_ *cobra.Command,
				_ doctor.Report,
				_ naja.DoctorRunOptions,
			) ([]doctor.FixSpec, error) {
				return []doctor.FixSpec{{
					ID:     "cache.dir",
					Action: "create cache dir",
					Apply:  func(context.Context) error { return nil },
					Recheck: func(context.Context) doctor.Check {
						return doctor.Check{
							ID:      "cache.dir",
							Group:   "Cache",
							Status:  doctor.StatusOK,
							Message: "ready",
						}
					},
				}}, nil
			},
		})
		naja.OrderBuiltins(root, docCmd)
		naja.Apply(root)

		return root
	}

	// --yes without --fix exits 2 at parse boundary.
	var out, errBuf bytes.Buffer

	rc := naja.ExecuteWithIO(
		t.Context(),
		buildRoot(true),
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"doctor", "--yes"}),
	)
	if rc != naja.ExitUsage || out.Len() != 0 {
		t.Fatalf("doctor --yes = (%d, %q, %q), want exit 2", rc, out.String(), errBuf.String())
	}

	// Failing check exits 1 and emits stderr --fix hint.
	out.Reset()
	errBuf.Reset()

	rc = naja.ExecuteWithIO(
		t.Context(),
		buildRoot(true),
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"doctor"}),
	)
	if rc != naja.ExitError ||
		!strings.Contains(errBuf.String(), "Run 'app doctor --fix' to apply 1 fix.") {
		t.Fatalf("doctor fail = (%d, %q)", rc, errBuf.String())
	}

	// Global --json works before subcommand (`app --json doctor --fix`) and exits 0 after repair.
	out.Reset()
	errBuf.Reset()

	rc = naja.ExecuteWithIO(
		t.Context(),
		buildRoot(true),
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"--json", "doctor", "--fix"}),
	)
	if rc != naja.ExitOK {
		t.Fatalf("--json doctor --fix = (%d, %q, %q)", rc, out.String(), errBuf.String())
	}

	var decoded map[string]any
	if err := json.Unmarshal(
		out.Bytes(),
		&decoded,
	); err != nil ||
		decoded["verdict"] != "No problems found." {
		t.Fatalf("unexpected doctor JSON: %q (%v)", out.String(), err)
	}
}
