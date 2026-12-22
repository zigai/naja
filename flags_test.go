package naja_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/term"
)

var errBackendOffline = errors.New("backend offline")

func TestFlagOrderGroupsChoicesEnvAndUnclampedWidth(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	cmd := &cobra.Command{Use: "logs", Short: "Display logs", RunE: noopRunE}

	fs := cmd.Flags()
	fs.BoolP("watch", "w", false, "Continue displaying new records")
	fs.IntP("lines", "n", 50, "Most recent lines")
	fs.BoolP("all", "a", false, "Display all lines")
	naja.SetFlagGroup(fs.Lookup("watch"), "Flags")
	naja.SetFlagGroup(fs.Lookup("lines"), "Flags")
	naja.SetFlagGroup(fs.Lookup("all"), "Flags")

	fs.StringP("level", "l", "", "Minimum log level")
	naja.SetMetavar(fs.Lookup("level"), "<choice>")
	naja.SetFlagChoices(cmd, "level", "trace", "debug", "info", "warn", "error")
	naja.SetFlagEnv(fs.Lookup("level"), "APP_LOG_LEVEL")
	naja.SetFlagGroup(fs.Lookup("level"), "Filter Flags")

	fs.Bool("json", false, "Emit JSON lines")
	naja.SetFlagGroup(fs.Lookup("json"), "Output Flags")

	naja.SetFlagGroupOrder(cmd, "Flags", "Filter Flags", "Output Flags")
	root.AddCommand(cmd)
	naja.Apply(root, naja.WithWidth(150))

	var out bytes.Buffer
	cmd.SetOut(&out)

	if err := cmd.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	text := out.String()

	// Registration order preserved (watch before lines before all before help).
	wIdx := strings.Index(text, "-w, --watch")
	nIdx := strings.Index(text, "-n, --lines")
	aIdx := strings.Index(text, "-a, --all")

	hIdx := strings.Index(text, "--help")
	if wIdx <= 0 || wIdx >= nIdx || nIdx >= aIdx || aIdx >= hIdx {
		t.Fatalf("flags did not preserve registration order:\n%s", text)
	}

	// Section headings appear in requested order.
	fSec := strings.Index(text, "\nFlags:\n")
	flSec := strings.Index(text, "\nFilter Flags:\n")

	oSec := strings.Index(text, "\nOutput Flags:\n")
	if fSec <= 0 || fSec >= flSec || flSec >= oSec {
		t.Fatalf("flag groups out of order:\n%s", text)
	}

	if !strings.Contains(text, "[choices: trace, debug, info, warn, error] [env: APP_LOG_LEVEL]") {
		t.Fatalf("missing choices/env annotation:\n%s", text)
	}

	// Single unified gutter across all flag groups.
	c1 := descColumn(t, text, "-w, --watch", "Continue displaying new records")
	c2 := descColumn(t, text, "-l, --level <choice>", "Minimum log level")

	c3 := descColumn(t, text, "--json", "Emit JSON lines")
	if c1 != c2 || c2 != c3 {
		t.Fatalf("misaligned flag groups: Flags=%d Filter=%d Output=%d\n%s", c1, c2, c3, text)
	}
}

func TestReusableFlagValidators(t *testing.T) {
	t.Parallel()

	t.Run("EnumValue accepts choices and aliases and rejects unknown", func(t *testing.T) {
		t.Parallel()

		var val string

		ev := naja.NewEnumValue(
			&val,
			[]string{"debug", "info", "warn", "error"},
			map[string]string{"warning": "warn"},
		)

		if err := ev.Set("WARNING"); err != nil {
			t.Fatalf("Set(WARNING) error = %v", err)
		}

		if val != "warn" {
			t.Fatalf("val = %q, want warn", val)
		}

		if err := ev.Set("bogus"); err == nil {
			t.Fatal("expected error for invalid enum choice")
		}
	})

	t.Run("BoundedIntValue enforces bounds", func(t *testing.T) {
		t.Parallel()

		var count int

		bv := naja.NewBoundedIntValue(&count, 0, 100)

		if err := bv.Set("0"); err != nil || count != 0 {
			t.Fatalf("Set(0) = %v, count=%d", err, count)
		}

		if err := bv.Set("100"); err != nil || count != 100 {
			t.Fatalf("Set(100) = %v, count=%d", err, count)
		}

		for _, bad := range []string{"-1", "101", "abc"} {
			if err := bv.Set(bad); err == nil {
				t.Errorf("Set(%q) succeeded, want error", bad)
			}
		}
	})

	t.Run("PositiveDurationValue rejects zero and negative", func(t *testing.T) {
		t.Parallel()

		var dur time.Duration

		dv := naja.NewPositiveDurationValue(&dur)

		if err := dv.Set("250ms"); err != nil || dur != 250*time.Millisecond {
			t.Fatalf("Set(250ms) = %v, dur=%v", err, dur)
		}

		for _, bad := range []string{"0s", "-1s", "nope"} {
			if err := dv.Set(bad); err == nil {
				t.Errorf("Set(%q) succeeded, want error", bad)
			}
		}
	})

	t.Run(
		"HumanDurationValue parses compound durations and rejects non-positive",
		func(t *testing.T) {
			t.Parallel()

			var dur time.Duration

			hv := naja.NewHumanDurationValue(&dur)

			if err := hv.Set("1w2d3h"); err != nil {
				t.Fatalf("Set(1w2d3h) error = %v", err)
			}

			want := (7*24 + 2*24 + 3) * time.Hour
			if dur != want {
				t.Fatalf("dur = %v, want %v", dur, want)
			}

			for _, bad := range []string{"", "0s", "-2d", "nope"} {
				if err := hv.Set(bad); err == nil {
					t.Errorf("Set(%q) succeeded, want error", bad)
				}
			}
		},
	)
}

func TestTypedFlagBinders(t *testing.T) {
	t.Parallel()

	type flagVals struct {
		mode    string
		level   string
		format  string
		port    int
		timeout time.Duration
		since   time.Duration
		input   string
		outDir  string
	}

	build := func() (*cobra.Command, *flagVals) {
		var vals flagVals

		root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}

		naja.EnumFlag(
			root,
			&vals.mode,
			"mode",
			"m",
			"fast",
			[]string{"fast", "slow"},
			map[string]string{"quick": "fast"},
			"Execution mode",
		)
		naja.EnumFlag(
			root,
			&vals.level,
			"level",
			"l",
			"info",
			[]string{"trace", "debug", "info", "warn", "error"},
			nil,
			"Log level",
		)
		naja.FormatFlag(root, &vals.format, "table", nil, "")
		naja.BoundedIntFlag(root, &vals.port, "port", "p", 0, 1, 65535, "TCP port")
		naja.PositiveDurationFlag(root, &vals.timeout, "timeout", "t", 5*time.Second, "Timeout")
		naja.HumanDurationFlag(root, &vals.since, "since", "s", 0, "Lookback window")
		naja.PathFlag(root, &vals.input, "input", "i", "", "Input file", "json", "yaml")
		naja.DirFlag(root, &vals.outDir, "out-dir", "d", "", "Output directory")

		naja.Apply(root, naja.WithWidth(140))

		return root, &vals
	}

	root, vals := build()

	if vals.mode != "fast" || vals.format != "table" || vals.port != 0 ||
		vals.timeout != 5*time.Second {
		t.Fatalf("unexpected initial defaults: %+v", *vals)
	}

	if root.Flags().ShorthandLookup("f") != nil {
		t.Fatal("FormatFlag should not bind -f shorthand")
	}

	var helpBuf bytes.Buffer
	root.SetOut(&helpBuf)

	if err := root.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	helpText := helpBuf.String()

	for _, want := range []string{
		"-m, --mode <fast|slow>",
		"-l, --level <choice>",
		"[choices: trace, debug, info, warn, error]",
		"--format <table|json|yaml>",
		"Output format [default: table]",
		"-p, --port <1-65535>",
		"-t, --timeout <duration>",
		"[default: 5s]",
		"-s, --since <duration>",
		"-i, --input <path>",
		"-d, --out-dir <dir>",
	} {
		if !strings.Contains(helpText, want) {
			t.Errorf("help missing %q:\n%s", want, helpText)
		}
	}

	// Inline choices should NOT duplicate [choices: ...] when metavar already lists them.
	if strings.Contains(helpText, "[choices: fast, slow]") ||
		strings.Contains(helpText, "[choices: table, json, yaml]") {
		t.Errorf("help duplicated inline choices:\n%s", helpText)
	}

	// Unset optional BoundedIntFlag (defVal 0 with minVal 1) and HumanDurationFlag (0s) omit noise defaults.
	if strings.Contains(helpText, "[default: 0]") || strings.Contains(helpText, "[default: 0s]") {
		t.Errorf("help leaked zero noise default:\n%s", helpText)
	}

	// Valid parse across all 7 binders.
	rValid, vValid := build()

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		rValid,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{
			"--mode", "quick",
			"--format", "JSON",
			"--port", "8080",
			"--timeout", "15s",
			"--since", "2d",
			"--input", "data.json",
			"--out-dir", "./out",
		}),
	)
	if code != naja.ExitOK {
		t.Fatalf("valid parse exit = %d, stderr=%q", code, stderr.String())
	}

	if vValid.mode != "fast" || vValid.format != "json" || vValid.port != 8080 ||
		vValid.timeout != 15*time.Second || vValid.since != 48*time.Hour ||
		vValid.input != "data.json" || vValid.outDir != "./out" {
		t.Fatalf("unexpected parsed values: %+v", *vValid)
	}

	// Invalid parse-boundary values return ExitUsage (2).
	for _, badArgs := range [][]string{
		{"--mode", "invalid"},
		{"--format", "xml"},
		{"--port", "0"},
		{"--port", "70000"},
		{"--timeout", "0s"},
		{"--since", "-1d"},
	} {
		rBad, _ := build()

		var outBad, errBad bytes.Buffer

		badCode := naja.ExecuteWithIO(
			t.Context(),
			rBad,
			strings.NewReader(""),
			&outBad,
			&errBad,
			naja.WithArgs(badArgs),
		)
		if badCode != naja.ExitUsage {
			t.Errorf(
				"args %v exit = %d, want %d (stderr=%q)",
				badArgs,
				badCode,
				naja.ExitUsage,
				errBad.String(),
			)
		}
	}

	// Verify completions via __complete.
	compCases := []struct {
		args        []string
		wantLines   []string
		wantDirLine string
	}{
		{
			args:        []string{cobra.ShellCompRequestCmd, "--mode", ""},
			wantLines:   []string{"fast", "slow"},
			wantDirLine: ":4",
		},
		{
			args:        []string{cobra.ShellCompRequestCmd, "--format", ""},
			wantLines:   []string{"table", "json", "yaml"},
			wantDirLine: ":4",
		},
		{
			args:        []string{cobra.ShellCompRequestCmd, "--port", ""},
			wantDirLine: ":4",
		},
		{
			args:        []string{cobra.ShellCompRequestCmd, "--since", ""},
			wantDirLine: ":4",
		},
		{
			args:        []string{cobra.ShellCompRequestCmd, "--input", ""},
			wantLines:   []string{"json", "yaml"},
			wantDirLine: ":8",
		},
		{
			args:        []string{cobra.ShellCompRequestCmd, "--out-dir", ""},
			wantDirLine: ":16",
		},
	}

	for _, tc := range compCases {
		rComp, _ := build()

		var outComp, errComp bytes.Buffer

		compCode := naja.ExecuteWithIO(
			t.Context(),
			rComp,
			strings.NewReader(""),
			&outComp,
			&errComp,
			naja.WithArgs(tc.args),
		)
		if compCode != naja.ExitOK {
			t.Fatalf("complete %v exit = %d, stderr=%q", tc.args, compCode, errComp.String())
		}

		lines := strings.Split(strings.TrimSpace(outComp.String()), "\n")
		for _, want := range tc.wantLines {
			if !slices.Contains(lines, want) {
				t.Errorf("complete %v missing %q in %v", tc.args, want, lines)
			}
		}

		if !slices.Contains(lines, tc.wantDirLine) {
			t.Errorf("complete %v missing directive %q in %v", tc.args, tc.wantDirLine, lines)
		}
	}
}

func TestExecuteCustomFormatterAndCleanup(t *testing.T) {
	t.Parallel()

	cleaned := false
	root := &cobra.Command{
		Use: "app",
		RunE: func(_ *cobra.Command, _ []string) error {
			return &naja.ExitCodeError{
				Code:    4,
				Err:     errBackendOffline,
				ErrCode: "backend_offline",
				Hint:    "Run 'app doctor' for details.",
			}
		},
	}
	root.PersistentFlags().Bool("json", false, "Emit JSON")
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"--json"}),
		naja.WithCleanup(func() { cleaned = true }),
		naja.WithErrorFormatter(func(w io.Writer, info naja.ErrorInfo) bool {
			_ = term.WriteJSON(w, map[string]any{
				"schema_version": 2,
				"code":           info.Code,
				"message":        info.Message,
				"hint":           info.Hint,
			})

			return true
		}),
	)

	if !cleaned {
		t.Fatal("WithCleanup callback did not run")
	}

	if code != 4 {
		t.Fatalf("exit = %d, want 4", code)
	}

	var payload map[string]any
	if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
		t.Fatalf("invalid custom json error: %v", err)
	}

	if payload["code"] != "backend_offline" || payload["hint"] != "Run 'app doctor' for details." {
		t.Fatalf("unexpected custom payload: %#v", payload)
	}
}
