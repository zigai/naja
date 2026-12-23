package naja_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/doctor"
	"github.com/zigai/naja/term"
)

func TestShortHFreeWhenUnbound(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{
		Use:   "app",
		Short: "Demo CLI",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"-h"}),
	)

	if code != naja.ExitUsage {
		t.Fatalf("exit code = %d, want %d (stderr=%q)", code, naja.ExitUsage, stderr.String())
	}

	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}

	if !strings.Contains(stderr.String(), "unknown shorthand flag: 'h'") {
		t.Fatalf("stderr = %q, want unknown shorthand flag message", stderr.String())
	}

	if !strings.Contains(stderr.String(), "Run 'app --help' for details.") {
		t.Fatalf("stderr = %q, want help hint", stderr.String())
	}
}

func TestShortHUsableForApplicationFlag(t *testing.T) {
	t.Parallel()

	var host string

	root := &cobra.Command{
		Use:   "app",
		Short: "Demo CLI",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	root.Flags().StringVarP(&host, "host", "h", "", "Target host")
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"-h", "example.com"}),
	)

	if code != naja.ExitOK {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	if host != "example.com" {
		t.Fatalf("host = %q, want %q", host, "example.com")
	}
}

func TestLongHelpExitsZeroOnStdout(t *testing.T) {
	t.Parallel()

	ran := false
	root := &cobra.Command{
		Use:   "app",
		Short: "Demo CLI",
	}
	inspect := &cobra.Command{
		Use:   "inspect <file>",
		Short: "Inspect a file",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, _ []string) error {
			ran = true
			return nil
		},
	}
	root.AddCommand(inspect)
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"inspect", "--help"}),
	)

	if code != naja.ExitOK {
		t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	if ran {
		t.Fatal("command RunE should not execute on --help")
	}

	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}

	if !strings.Contains(stdout.String(), "--help") ||
		strings.Contains(stdout.String(), "-h, --help") {
		t.Fatalf("unexpected help output:\n%s", stdout.String())
	}

	if !strings.Contains(stdout.String(), "Show help") {
		t.Fatalf("help output missing capitalized Show help:\n%s", stdout.String())
	}
}

func TestOrderBuiltinsPreservesDeclarationOrder(t *testing.T) {
	t.Parallel()

	for _, applyFirst := range []bool{false, true} {
		name := "order_then_apply"
		if applyFirst {
			name = "apply_then_order"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := &cobra.Command{Use: "app", Short: "Demo CLI"}
			runCmd := &cobra.Command{Use: "run", Short: "Run workflow", RunE: noopRunE}
			statusCmd := &cobra.Command{Use: "status", Short: "Show status", RunE: noopRunE}
			buildCmd := &cobra.Command{Use: "build", Short: "Build artifacts", RunE: noopRunE}
			doctorCmd := &cobra.Command{
				Use:   "doctor",
				Short: "Diagnose environment",
				RunE:  noopRunE,
			}

			root.AddCommand(runCmd, statusCmd, buildCmd)

			if applyFirst {
				naja.Apply(root)
				naja.OrderBuiltins(root, doctorCmd)
			} else {
				naja.OrderBuiltins(root, doctorCmd)
				naja.Apply(root)
			}

			got := visibleCommandNames(root)

			want := []string{"run", "status", "build", "completion", "doctor", "help"}
			if !slices.Equal(got, want) {
				t.Fatalf("command order = %v, want %v", got, want)
			}

			var stdout, stderr bytes.Buffer

			code := naja.ExecuteWithIO(
				t.Context(),
				root,
				strings.NewReader(""),
				&stdout,
				&stderr,
				naja.WithArgs([]string{"completion", "bash", "--help"}),
			)
			if code != naja.ExitOK {
				t.Fatalf("completion bash --help exit = %d, stderr=%q", code, stderr.String())
			}

			if !strings.Contains(stdout.String(), "Disable completion descriptions") {
				t.Fatalf("expected capitalized completion flag description:\n%s", stdout.String())
			}
		})
	}
}

func TestBindVersionUsesUpperVAndLeavesLowerVFree(t *testing.T) {
	t.Parallel()

	var verbose bool

	preRan := false

	newRoot := func() *cobra.Command {
		root := &cobra.Command{
			Use:   "app",
			Short: "Demo CLI",
			PreRunE: func(_ *cobra.Command, _ []string) error {
				preRan = true
				return nil
			},
			RunE: noopRunE,
		}
		root.Flags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose output")
		naja.BindVersion(root, term.VersionInfo{
			Version: "1.4.2",
			Commit:  "3f2c1ab",
			Date:    "2026-09-28",
		})
		naja.Apply(root)

		return root
	}

	for _, flag := range []string{"-V", "--version"} {
		preRan = false

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{flag}),
		)
		if code != naja.ExitOK {
			t.Fatalf("%s exit = %d, want 0 (stderr=%q)", flag, code, stderr.String())
		}

		if preRan {
			t.Fatalf("%s should not trigger PreRunE", flag)
		}

		want := "app 1.4.2 (3f2c1ab, 2026-09-28)\n"
		if stdout.String() != want {
			t.Fatalf("%s stdout = %q, want %q", flag, stdout.String(), want)
		}

		if stderr.Len() != 0 {
			t.Fatalf("%s stderr = %q, want empty", flag, stderr.String())
		}
	}

	verbose = false

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		newRoot(),
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"-v"}),
	)
	if code != naja.ExitOK {
		t.Fatalf("-v exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	if !verbose {
		t.Fatal("-v should bind --verbose")
	}
}

func TestVersionInfoFallback(t *testing.T) {
	t.Parallel()

	resolved := (term.VersionInfo{}).Resolve()
	if resolved.Version == "" {
		t.Fatal("expected non-empty fallback version")
	}
}

func TestConfigureSortingAndApplyDoNotRaceCobraCommands(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	root.AddCommand(
		&cobra.Command{Use: "zeta", Short: "Zeta", RunE: noopRunE},
		&cobra.Command{Use: "alpha", Short: "Alpha", RunE: noopRunE},
	)

	start := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()

		<-start

		for range 50 {
			naja.ConfigureSorting()
		}
	}()

	go func() {
		defer wg.Done()

		<-start

		for range 20 {
			other := &cobra.Command{Use: "other", Short: "Other"}
			other.AddCommand(&cobra.Command{Use: "b", RunE: noopRunE})
			naja.Apply(other)
			naja.OrderBuiltins(other, nil)
		}
	}()

	go func() {
		defer wg.Done()

		<-start

		for range 200 {
			got := visibleCommandNames(root)
			if !slices.Equal(got, []string{"zeta", "alpha"}) {
				t.Errorf("command order = %v, want [zeta alpha]", got)
				return
			}
		}
	}()

	close(start)
	wg.Wait()
}

func TestMarkGroupAvoidsDuplicateUsageAndEnforcesSubcommand(t *testing.T) {
	t.Parallel()

	t.Run("MarkGroup and manual RequireSubcommand emit single usage line", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		marked := &cobra.Command{Use: "config", Short: "Manage configuration"}
		marked.AddCommand(&cobra.Command{Use: "show", Short: "Show config", RunE: noopRunE})
		naja.MarkGroup(marked)

		manual := &cobra.Command{
			Use:   "jobs",
			Short: "Manage jobs",
			RunE:  naja.RequireSubcommand,
		}
		manual.AddCommand(&cobra.Command{Use: "list", Short: "List jobs", RunE: noopRunE})

		root.AddCommand(marked, manual)
		naja.Apply(root)

		for _, sub := range []*cobra.Command{marked, manual} {
			var out bytes.Buffer
			sub.SetOut(&out)

			if err := sub.Help(); err != nil {
				t.Fatalf("%s Help() error = %v", sub.Name(), err)
			}

			sub.SetOut(nil)

			wantLine := fmt.Sprintf("  app %s <command> [flags]", sub.Name())
			if count := strings.Count(out.String(), wantLine); count != 1 {
				t.Fatalf(
					"%s help has %d occurrences of %q:\n%s",
					sub.Name(),
					count,
					wantLine,
					out.String(),
				)
			}

			if strings.Contains(out.String(), fmt.Sprintf("  app %s [flags]", sub.Name())) {
				t.Fatalf("%s help has duplicate runnable usage line:\n%s", sub.Name(), out.String())
			}
		}

		// Bare group invocation exits 2 with help on stdout and empty stderr.
		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"config"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf(
				"bare group exit = %d, want %d (stderr=%q)",
				code,
				naja.ExitUsage,
				stderr.String(),
			)
		}

		if !strings.Contains(stdout.String(), "app config <command> [flags]") {
			t.Fatalf("bare group stdout missing usage:\n%s", stdout.String())
		}

		if stderr.Len() != 0 {
			t.Fatalf("bare group stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("RequireSubcommand without Apply still suppresses duplicate usage", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		naja.Apply(root)

		// Group added after Apply and given RunE = RequireSubcommand directly.
		lateGroup := &cobra.Command{
			Use:   "late",
			Short: "Late group",
			RunE:  naja.RequireSubcommand,
		}
		lateGroup.AddCommand(&cobra.Command{Use: "ping", Short: "Ping", RunE: noopRunE})
		root.AddCommand(lateGroup)

		var out bytes.Buffer
		lateGroup.SetOut(&out)

		if err := lateGroup.Help(); err != nil {
			t.Fatalf("Help() error = %v", err)
		}

		if strings.Contains(out.String(), "  app late [flags]") {
			t.Fatalf("late group emitted duplicate usage line:\n%s", out.String())
		}
	})
}

func TestOrderBuiltinsGroupAwareAndHelpAlwaysLast(t *testing.T) {
	t.Parallel()

	t.Run("assigns unassigned builtins to last group with 20+ commands", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.AddGroup(
			&cobra.Group{ID: "core", Title: "Core"},
			&cobra.Group{ID: "ops", Title: "Ops"},
			&cobra.Group{ID: "meta", Title: "Meta"},
		)

		for i := range 20 {
			grp := "core"
			if i >= 10 {
				grp = "ops"
			}

			root.AddCommand(&cobra.Command{
				Use:     fmt.Sprintf("cmd-%02d", i),
				Short:   "Run command",
				GroupID: grp,
				RunE:    noopRunE,
			})
		}

		// Force help command initialization early so OrderBuiltins must move it after doctor.
		root.InitDefaultHelpCmd()

		doctorCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			Collect: func(_ context.Context, _ *cobra.Command, _ naja.DoctorRunOptions) (doctor.Report, error) {
				return doctor.Report{}, nil
			},
		})

		naja.OrderBuiltins(root, doctorCmd)
		naja.Apply(root)

		var out bytes.Buffer
		root.SetOut(&out)

		if err := root.Help(); err != nil {
			t.Fatalf("Help() error = %v", err)
		}

		if strings.Contains(out.String(), "Additional Commands:") {
			t.Fatalf("help should not emit Additional Commands catch-all:\n%s", out.String())
		}

		names := visibleCommandNames(root)
		if n := len(names); n < 23 {
			t.Fatalf("expected >= 23 commands, got %d: %v", n, names)
		}

		tail := names[len(names)-3:]
		if !slices.Equal(tail, []string{"completion", "doctor", "help"}) {
			t.Fatalf("tail = %v, want [completion doctor help]", tail)
		}
	})

	t.Run("preserves explicit valid doctor GroupID and keeps help last", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.AddGroup(
			&cobra.Group{ID: "core", Title: "Core"},
			&cobra.Group{ID: "meta", Title: "Meta"},
		)
		root.AddCommand(&cobra.Command{
			Use:     "run",
			Short:   "Run",
			GroupID: "core",
			RunE:    noopRunE,
		})

		doctorCmd := &cobra.Command{
			Use:     "doctor",
			Short:   "Diagnose",
			GroupID: "core",
			RunE:    noopRunE,
		}

		naja.OrderBuiltins(root, doctorCmd)
		naja.Apply(root)

		if doctorCmd.GroupID != "core" {
			t.Fatalf("doctorCmd.GroupID = %q, want core", doctorCmd.GroupID)
		}

		names := visibleCommandNames(root)
		if names[len(names)-1] != "help" {
			t.Fatalf("last command = %q, want help (all=%v)", names[len(names)-1], names)
		}
	})

	t.Run("custom help added via AddCommand is not duplicated", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.AddGroup(
			&cobra.Group{ID: "core", Title: "Core"},
			&cobra.Group{ID: "ops", Title: "Ops"},
			&cobra.Group{ID: "meta", Title: "Meta"},
		)

		for i := range 20 {
			grp := "core"
			if i >= 10 {
				grp = "ops"
			}

			root.AddCommand(&cobra.Command{
				Use:     fmt.Sprintf("cmd-%02d", i),
				Short:   "Run command",
				GroupID: grp,
				RunE:    noopRunE,
			})
		}

		customHelp := &cobra.Command{
			Use:   "help [command]",
			Short: "Custom help command",
			RunE:  noopRunE,
		}
		root.AddCommand(customHelp)

		doctorCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			Collect: func(_ context.Context, _ *cobra.Command, _ naja.DoctorRunOptions) (doctor.Report, error) {
				return doctor.Report{}, nil
			},
		})

		naja.OrderBuiltins(root, doctorCmd)
		naja.Apply(root)

		helpCount := 0

		for _, sub := range root.Commands() {
			if sub.Name() == "help" {
				helpCount++
			}
		}

		if helpCount != 1 {
			t.Fatalf(
				"help subcommand count = %d, want 1 (all=%v)",
				helpCount,
				visibleCommandNames(root),
			)
		}

		if customHelp.GroupID != "meta" {
			t.Fatalf("customHelp.GroupID = %q, want meta", customHelp.GroupID)
		}

		names := visibleCommandNames(root)
		if names[len(names)-1] != "help" {
			t.Fatalf("last command = %q, want help (all=%v)", names[len(names)-1], names)
		}

		var out bytes.Buffer
		root.SetOut(&out)

		if err := root.Help(); err != nil {
			t.Fatalf("Help() error = %v", err)
		}

		if strings.Contains(out.String(), "Additional Commands:") {
			t.Fatalf("help should not emit Additional Commands catch-all:\n%s", out.String())
		}
	})
}

func TestNamedPlaceholderArgsAndAutoArguments(t *testing.T) {
	t.Parallel()

	newRoot := func() (*cobra.Command, *[]string) {
		var captured []string

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.PersistentFlags().Bool("json", false, "Emit JSON")

		copyCmd := &cobra.Command{
			Use:   "copy <src> <dst>",
			Short: "Copy a file",
			Args: naja.ExactArgs(
				naja.Argument{Name: "<src>", Description: "Source path"},
				naja.Argument{Name: "dst", Description: "Destination path"},
			),
			RunE: func(_ *cobra.Command, args []string) error {
				captured = slices.Clone(args)
				return nil
			},
		}

		batchCmd := &cobra.Command{
			Use:   "batch <first> [more...]",
			Short: "Process items",
			Args: naja.MinArgs(
				2,
				naja.Argument{Name: "<first>", Description: "First item"},
			),
			RunE: noopRunE,
		}

		rangeCmd := &cobra.Command{
			Use:   "range <one> [two]",
			Short: "Accept one or two items",
			Args: naja.RangeArgs(
				1,
				2,
				naja.Argument{Name: "<one>", Description: "Required item"},
			),
			RunE: noopRunE,
		}

		leafNoArgs := &cobra.Command{
			Use:   "ping",
			Short: "Ping",
			Args:  naja.NoArgs,
			RunE:  noopRunE,
		}

		doctorCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			SupportFix: true,
			Collect: func(_ context.Context, _ *cobra.Command, _ naja.DoctorRunOptions) (doctor.Report, error) {
				return doctor.Report{}, nil
			},
		})

		root.AddCommand(copyCmd, batchCmd, rangeCmd, leafNoArgs, doctorCmd)
		naja.Apply(root)

		return root, &captured
	}

	// Auto-registered Arguments section in help output.
	root, _ := newRoot()

	copyCmd, _, _ := root.Find([]string{"copy"})

	var helpBuf bytes.Buffer
	copyCmd.SetOut(&helpBuf)

	if err := copyCmd.Help(); err != nil {
		t.Fatalf("copy Help() error = %v", err)
	}

	if !strings.Contains(helpBuf.String(), "Arguments:") ||
		!strings.Contains(helpBuf.String(), "<src>") ||
		!strings.Contains(helpBuf.String(), "Source path") {
		t.Fatalf("expected auto-registered Arguments section:\n%s", helpBuf.String())
	}

	// ExactArgs missing 1st, missing 2nd, valid, excess.
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{
			name:     "exact missing first named placeholder",
			args:     []string{"copy"},
			wantCode: naja.ExitUsage,
			wantErr:  "missing required argument <src>",
		},
		{
			name:     "exact missing second named placeholder wrapped in brackets",
			args:     []string{"copy", "a.txt"},
			wantCode: naja.ExitUsage,
			wantErr:  "missing required argument <dst>",
		},
		{
			name:     "exact valid",
			args:     []string{"copy", "a.txt", "b.txt"},
			wantCode: naja.ExitOK,
		},
		{
			name:     "exact unexpected",
			args:     []string{"copy", "a.txt", "b.txt", "extra"},
			wantCode: naja.ExitUsage,
			wantErr:  `unexpected argument "extra"`,
		},
		{
			name:     "min missing named",
			args:     []string{"batch"},
			wantCode: naja.ExitUsage,
			wantErr:  "missing required argument <first>",
		},
		{
			name:     "min missing unnamed fallback",
			args:     []string{"batch", "one"},
			wantCode: naja.ExitUsage,
			wantErr:  "missing required argument (expected at least 2, received 1)",
		},
		{
			name:     "min valid with extra",
			args:     []string{"batch", "one", "two", "three"},
			wantCode: naja.ExitOK,
		},
		{
			name:     "range missing named",
			args:     []string{"range"},
			wantCode: naja.ExitUsage,
			wantErr:  "missing required argument <one>",
		},
		{
			name:     "range valid upper bound",
			args:     []string{"range", "one", "two"},
			wantCode: naja.ExitOK,
		},
		{
			name:     "range unexpected",
			args:     []string{"range", "one", "two", "three"},
			wantCode: naja.ExitUsage,
			wantErr:  `unexpected argument "three"`,
		},
		{
			name:     "leaf NoArgs rejects positional",
			args:     []string{"ping", "extra"},
			wantCode: naja.ExitUsage,
			wantErr:  `unexpected argument "extra"`,
		},
		{
			name:     "root unknown command",
			args:     []string{"bogus"},
			wantCode: naja.ExitUsage,
			wantErr:  `unknown command "bogus" for "app"`,
		},
		{
			name:     "doctor yes without fix still errors normally",
			args:     []string{"doctor", "--yes"},
			wantCode: naja.ExitUsage,
			wantErr:  "--yes requires --fix",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r, captured := newRoot()

			var stdout, stderr bytes.Buffer

			code := naja.ExecuteWithIO(
				t.Context(),
				r,
				strings.NewReader(""),
				&stdout,
				&stderr,
				naja.WithArgs(tc.args),
			)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, tc.wantCode, stderr.String())
			}

			if tc.wantErr != "" && !strings.Contains(stderr.String(), tc.wantErr) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantErr)
			}

			if tc.name == "exact valid" && !slices.Equal(*captured, []string{"a.txt", "b.txt"}) {
				t.Fatalf("captured args = %v", *captured)
			}
		})
	}

	// Verify JSON error envelope emits invalid_argument code for missing named arg.
	r, _ := newRoot()

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		r,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"copy", "--json"}),
	)
	if code != naja.ExitUsage {
		t.Fatalf("json copy exit = %d, want %d", code, naja.ExitUsage)
	}

	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal json error: %v (%q)", err, stderr.String())
	}

	if env.Error.Code != naja.CodeInvalidArgument ||
		!strings.Contains(env.Error.Message, "missing required argument <src>") {
		t.Fatalf("unexpected json error envelope: %+v", env)
	}
}

func TestVersionJSONDirtyCompletionFlagAndComposeArgs(t *testing.T) {
	t.Parallel()

	t.Run("version --json emits dirty metadata", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
		root.PersistentFlags().Bool("json", false, "Emit JSON")
		naja.BindVersion(root, term.VersionInfo{
			Version: "2.1.0",
			Commit:  "abc1234",
			Date:    "2026-12-22",
			Dirty:   true,
		})
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"--version", "--json"}),
		)
		if code != naja.ExitOK || stderr.Len() != 0 {
			t.Fatalf("--version --json = (%d, %q, %q)", code, stdout.String(), stderr.String())
		}

		var decoded term.VersionInfo
		if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
			t.Fatalf("unmarshal version json: %v (%q)", err, stdout.String())
		}

		if decoded.Version != "2.1.0" || decoded.Commit != "abc1234" || !decoded.Dirty {
			t.Fatalf("unexpected version json: %+v", decoded)
		}
	})

	t.Run("BindCompletionFlag on positional root bypasses ExactArgs", func(t *testing.T) {
		t.Parallel()

		ran := false
		root := &cobra.Command{
			Use:   "note <title>",
			Short: "Manage notes",
			Args:  naja.ExactArgs(naja.Argument{Name: "title", Description: "Note title"}),
			RunE: func(_ *cobra.Command, _ []string) error {
				ran = true
				return nil
			},
		}
		naja.BindCompletionFlag(root)
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"--completion", "bash"}),
		)
		if code != naja.ExitOK || ran || stderr.Len() != 0 || stdout.Len() == 0 {
			t.Fatalf(
				"--completion bash = (code=%d ran=%v stderr=%q len=%d)",
				code,
				ran,
				stderr.String(),
				stdout.Len(),
			)
		}
	})

	t.Run("ComposeArgs preserves Arguments help metadata", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{
			Use:   "app <file>",
			Short: "Demo",
			Args: naja.ComposeArgs(
				naja.ExactArgs(naja.Argument{Name: "file", Description: "Input file"}),
			),
			RunE: noopRunE,
		}
		naja.Apply(root)

		var out bytes.Buffer
		root.SetOut(&out)

		if err := root.Help(); err != nil {
			t.Fatalf("Help error = %v", err)
		}

		if !strings.Contains(out.String(), "<file>") ||
			!strings.Contains(out.String(), "Input file") {
			t.Fatalf("expected <file> argument in help:\n%s", out.String())
		}
	})

	t.Run("safe help unknown command exits 2 with suggestion", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo"}
		root.AddCommand(&cobra.Command{Use: "status", Short: "Show status", RunE: noopRunE})
		naja.OrderBuiltins(root, nil)
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"help", "statuz"}),
		)
		if code != naja.ExitUsage || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), "status") {
			t.Fatalf("help statuz = (%d, %q, %q)", code, stdout.String(), stderr.String())
		}
	})

	t.Run("isJSONMode ignores --json used as value of another flag", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
		root.Flags().Bool("json", false, "Emit JSON")
		root.Flags().StringP("grep", "g", "", "Pattern")
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"--grep", "--json", "--bogus"}),
		)
		if code != naja.ExitUsage || strings.HasPrefix(strings.TrimSpace(stderr.String()), "{") {
			t.Fatalf(
				"expected human error when --json is --grep value, got (%d, %q)",
				code,
				stderr.String(),
			)
		}
	})
}

func TestYieldedShorthandResolvesToPersistentFlag(t *testing.T) {
	t.Parallel()

	var (
		config, component, since string
		args                     []string
	)

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	root.PersistentFlags().StringVarP(&config, "config", "c", "", "Config file")

	logs := &cobra.Command{
		Use:         "logs",
		Short:       "Show logs",
		Annotations: map[string]string{"naja.yield_persistent_shorthands": "true"},
		RunE: func(_ *cobra.Command, got []string) error {
			args = got
			return nil
		},
	}
	logs.Flags().StringVarP(&component, "component", "c", "", "Component")
	logs.Flags().SetInterspersed(false)
	logs.PersistentFlags().StringVar(&since, "since", "", "Start time")
	root.AddCommand(logs)
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{
			"logs", "-c", "custom.yaml", "--component", "api", "--since", "1h", "tail", "--raw",
		}),
	)
	if code != naja.ExitOK {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}

	if config != "custom.yaml" || component != "api" || since != "1h" {
		t.Fatalf("config=%q component=%q since=%q", config, component, since)
	}

	if !slices.Equal(args, []string{"tail", "--raw"}) {
		t.Fatalf("args = %v, want [tail --raw]", args)
	}
}

func TestCobraDefaultFlagsReleaseShorthands(t *testing.T) {
	t.Parallel()

	t.Run("help initialized before Apply frees -h", func(t *testing.T) {
		t.Parallel()

		var host string

		root := &cobra.Command{Use: "app", Short: "Demo CLI", RunE: noopRunE}
		root.InitDefaultHelpFlag()
		naja.Apply(root)
		root.Flags().StringVarP(&host, "host", "h", "", "Target host")

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"-h", "example.com"}),
		)
		if code != naja.ExitOK || host != "example.com" {
			t.Fatalf("exit = %d host = %q (stderr=%q)", code, host, stderr.String())
		}
	})

	t.Run("version initialized before BindVersion moves to -V", func(t *testing.T) {
		t.Parallel()

		var verbose bool

		root := &cobra.Command{Use: "app", Short: "Demo CLI", Version: "dev", RunE: noopRunE}
		root.InitDefaultVersionFlag()
		naja.BindVersion(root, term.VersionInfo{Version: "1.4.2"})
		root.Flags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose output")
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"-V"}),
		)
		if code != naja.ExitOK || !strings.HasPrefix(stdout.String(), "app 1.4.2") {
			t.Fatalf("-V = (%d, %q, %q)", code, stdout.String(), stderr.String())
		}
	})
}

func TestCompletionFlagSkipsPersistentPreRun(t *testing.T) {
	t.Parallel()

	errConfig := errors.New("load config")

	execute := func(args ...string) (int, string, string) {
		root := &cobra.Command{
			Use:               "app",
			Short:             "Demo CLI",
			PersistentPreRunE: func(_ *cobra.Command, _ []string) error { return errConfig },
			RunE:              noopRunE,
		}
		naja.BindCompletionFlag(root)
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs(args),
		)

		return code, stdout.String(), stderr.String()
	}

	code, stdout, stderr := execute("--completion", "bash")
	if code != naja.ExitOK || !strings.Contains(stdout, "bash completion") {
		t.Fatalf("--completion bash = (%d, %d bytes, %q)", code, len(stdout), stderr)
	}

	code, _, stderr = execute()
	if code != naja.ExitError || !strings.Contains(stderr, errConfig.Error()) {
		t.Fatalf("plain run = (%d, %q), want hook error", code, stderr)
	}
}

func visibleCommandNames(cmd *cobra.Command) []string {
	var names []string

	for _, sub := range cmd.Commands() {
		if sub.Hidden || sub.Deprecated != "" {
			continue
		}

		if sub.IsAvailableCommand() || sub.Name() == "help" {
			names = append(names, sub.Name())
		}
	}

	return names
}

func noopRunE(_ *cobra.Command, _ []string) error {
	return nil
}
