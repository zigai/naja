package naja_test

import (
	"bytes"
	"errors"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/term"
)

type statusValue string

func (s *statusValue) String() string     { return string(*s) }
func (s *statusValue) Set(v string) error { *s = statusValue(v); return nil }
func (s *statusValue) Type() string       { return "status" }

type customBoolValue bool

func (b *customBoolValue) String() string {
	if *b {
		return "true"
	}

	return "false"
}

func (b *customBoolValue) Set(v string) error {
	*b = v == "true" || v == ""
	return nil
}

func (b *customBoolValue) Type() string     { return "custombool" }
func (b *customBoolValue) IsBoolFlag() bool { return true }

func TestHelpMetavarsDefaultsAndUnifiedGutter(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{
		Use:   "app",
		Short: "Manage jobs",
	}
	root.PersistentFlags().StringP("config", "c", "", "Configuration file path")
	naja.SetMetavar(root.PersistentFlags().Lookup("config"), "<path>")
	root.PersistentFlags().Bool("json", false, "Emit JSON output")

	listCmd := &cobra.Command{
		Use:     "list [target]",
		Aliases: []string{"ls"},
		Short:   "Show active jobs",
		RunE:    noopRunE,
	}
	naja.SetArguments(listCmd, naja.Argument{
		Name:        "[target]",
		Description: "Optional job filter target",
	})
	listCmd.Flags().StringP("output", "o", "", "Output destination")
	naja.SetMetavar(listCmd.Flags().Lookup("output"), "path")
	listCmd.Flags().IntP("limit", "l", 20, "Maximum results")
	listCmd.Flags().Int("offset", 0, "Result offset")
	listCmd.Flags().Duration("timeout", 30*time.Second, "Request timeout")
	listCmd.Flags().Duration("delay", 0, "Initial delay")
	listCmd.Flags().StringSlice("tag", nil, "Filter tags")
	listCmd.Flags().Bool("strict", true, "Fail on warnings")
	listCmd.Flags().Bool("quiet", false, "Suppress notices")

	var status statusValue
	listCmd.Flags().Var(&status, "status", "Filter by status")

	root.AddCommand(listCmd)
	naja.Apply(root, naja.WithWidth(100))

	var rootOut bytes.Buffer
	root.SetOut(&rootOut)

	if err := root.Help(); err != nil {
		t.Fatalf("root.Help() error = %v", err)
	}

	if !strings.Contains(rootOut.String(), "  list, ls") {
		t.Fatalf("root help missing alias display:\n%s", rootOut.String())
	}

	var out bytes.Buffer
	listCmd.SetOut(&out)

	if err := listCmd.Help(); err != nil {
		t.Fatalf("listCmd.Help() error = %v", err)
	}

	helpText := out.String()

	required := []string{
		"Arguments:",
		"[target]",
		"-o, --output <path>",
		"-l, --limit <int>",
		"[default: 20]",
		"--timeout <duration>",
		"[default: 30s]",
		"--tag <string...>",
		"--strict",
		"[default: true]",
		"--status <value>",
		"Global Flags:",
		"-c, --config <path>",
	}
	for _, want := range required {
		if !strings.Contains(helpText, want) {
			t.Errorf("help missing %q:\n%s", want, helpText)
		}
	}

	forbidden := []string{
		"[default: false]",
		"[default: 0]",
		"[default: 0s]",
		"[default: ]",
		"[default: []]",
		"--status <status>",
		"--quiet <bool>",
		"--json <bool>",
	}
	for _, bad := range forbidden {
		if strings.Contains(helpText, bad) {
			t.Errorf("help should not contain %q:\n%s", bad, helpText)
		}
	}

	// Verify Arguments, Flags, and Global Flags share one unified description column.
	argCol := descColumn(t, helpText, "[target]", "Optional job filter target")
	flagCol := descColumn(t, helpText, "-o, --output <path>", "Output destination")

	globalCol := descColumn(t, helpText, "-c, --config <path>", "Configuration file path")
	if argCol != flagCol || flagCol != globalCol {
		t.Fatalf(
			"misaligned gutters: args=%d flags=%d global=%d\n%s",
			argCol,
			flagCol,
			globalCol,
			helpText,
		)
	}
}

func TestHelpWrappingClampingAndVerbatimBlocks(t *testing.T) {
	t.Setenv("COLUMNS", "40")

	root := &cobra.Command{
		Use: "app",
		Long: "First authored paragraph.\n\n" +
			"  indented literal block\n" +
			"    keepExactCasing --flag",
		Example: "  app run --target prod\n  app run -- --raw-arg",
		RunE:    noopRunE,
	}
	root.Flags().String(
		"sort",
		"",
		"Sort results by updated, created, name, status, region, owner, identifier, priority, or duration",
	)
	naja.Apply(root)

	var out bytes.Buffer
	root.SetOut(&out)

	if err := root.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	helpText := out.String()

	// Authored multi-line Long and Example blocks are preserved verbatim.
	if !strings.Contains(helpText, "  indented literal block\n    keepExactCasing --flag") {
		t.Fatalf("multi-line Long block was altered:\n%s", helpText)
	}

	if !strings.Contains(helpText, "  app run --target prod\n  app run -- --raw-arg") {
		t.Fatalf("Examples block was altered:\n%s", helpText)
	}

	// COLUMNS=40 is clamped to minimum 60, and continuation lines keep hanging indent.
	var sortCol int

	foundContinuation := false

	for line := range strings.SplitSeq(helpText, "\n") {
		if w := utf8.RuneCountInString(line); w > 60 {
			t.Errorf("line exceeds clamped width 60 (len=%d): %q", w, line)
		}

		if strings.Contains(line, "--sort <string>") {
			sortCol = strings.Index(line, "Sort results")
		} else if sortCol > 0 && strings.Contains(line, "duration") {
			leading := len(line) - len(strings.TrimLeft(line, " "))
			if leading != sortCol {
				t.Errorf("hanging indent = %d, want %d (line=%q)", leading, sortCol, line)
			}

			foundContinuation = true
		}
	}

	if !foundContinuation {
		t.Fatalf("expected wrapped continuation line for --sort:\n%s", helpText)
	}
}

func descColumn(t *testing.T, text string, label string, desc string) int {
	t.Helper()

	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, label) && strings.Contains(line, desc) {
			return strings.Index(line, desc)
		}
	}

	t.Fatalf("could not find row with label %q and desc %q in:\n%s", label, desc, text)

	return 0
}

func TestVersionAndHelpAlwaysLastInFlags(t *testing.T) {
	t.Parallel()

	orders := []struct {
		name  string
		build func() *cobra.Command
	}{
		{
			name: "version_then_apply_then_flags",
			build: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
				naja.Apply(root)
				root.Flags().Bool("alpha", false, "Alpha option")
				root.Flags().String("beta", "", "Beta option")

				return root
			},
		},
		{
			name: "apply_then_flags_then_version",
			build: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				naja.Apply(root)
				root.Flags().Bool("alpha", false, "Alpha option")
				root.Flags().String("beta", "", "Beta option")
				naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})

				return root
			},
		},
		{
			name: "flags_then_version_then_apply",
			build: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().Bool("alpha", false, "Alpha option")
				root.Flags().String("beta", "", "Beta option")
				naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
				naja.Apply(root)

				return root
			},
		},
	}

	for _, tc := range orders {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := tc.build()

			var out bytes.Buffer
			root.SetOut(&out)

			if err := root.Help(); err != nil {
				t.Fatalf("Help() error = %v", err)
			}

			text := out.String()
			alphaIdx := strings.Index(text, "--alpha")
			betaIdx := strings.Index(text, "--beta")
			verIdx := strings.Index(text, "-V, --version")
			helpIdx := strings.Index(text, "--help")

			if alphaIdx <= 0 || alphaIdx >= betaIdx || betaIdx >= verIdx || verIdx >= helpIdx {
				t.Fatalf(
					"unexpected flag ordering (alpha=%d beta=%d version=%d help=%d):\n%s",
					alphaIdx,
					betaIdx,
					verIdx,
					helpIdx,
					text,
				)
			}
		})
	}
}

func TestUsageFuncAndBoolSuppression(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{
		Use:     "app",
		Short:   "Demo",
		Long:    "Long description omitted in Usage().",
		Example: "  app --verbose",
		RunE:    noopRunE,
	}
	root.Flags().BoolP("verbose", "v", false, "Enable verbose output")

	var custom customBoolValue

	flag := root.Flags().VarPF(&custom, "custom", "", "Custom bool flag")
	flag.NoOptDefVal = "true"
	flag.DefValue = "false"

	naja.Apply(root)

	var out bytes.Buffer
	root.SetOut(&out)

	if err := root.Usage(); err != nil {
		t.Fatalf("Usage() error = %v", err)
	}

	text := out.String()
	if strings.Contains(text, "Long description omitted") || strings.Contains(text, "Examples:") {
		t.Fatalf("Usage() should omit Long description and Examples:\n%s", text)
	}

	for _, bad := range []string{"[=true|false]", "<bool>", "<custombool>", "[default: false]"} {
		if strings.Contains(text, bad) {
			t.Fatalf("Usage() should not contain %q:\n%s", bad, text)
		}
	}

	if !strings.Contains(text, "Usage:\n  app [flags]") || !strings.Contains(text, "Flags:") {
		t.Fatalf("Usage() missing expected sections:\n%s", text)
	}
}

func TestHideDefaultAndSetDefaultText(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
	root.Flags().Int("port", 8080, "Listen port")
	naja.HideDefault(root.Flags().Lookup("port"))

	root.Flags().String("config", "", "Config file path")
	naja.SetDefaultText(root.Flags().Lookup("config"), "~/.config/app.yaml")

	root.Flags().String("mode", "fast", "Execution mode")
	naja.SetDefaultText(root.Flags().Lookup("mode"), "auto")

	root.Flags().String("cleared", "keep", "Cleared override")
	naja.SetDefaultText(root.Flags().Lookup("cleared"), "temp")
	naja.SetDefaultText(root.Flags().Lookup("cleared"), "")

	naja.Apply(root, naja.WithWidth(120))

	var out bytes.Buffer
	root.SetOut(&out)

	if err := root.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	text := out.String()
	if strings.Contains(text, "[default: 8080]") {
		t.Fatalf("HideDefault failed to suppress [default: 8080]:\n%s", text)
	}

	for _, want := range []string{
		"[default: ~/.config/app.yaml]",
		"[default: auto]",
		"[default: keep]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("help missing %q:\n%s", want, text)
		}
	}
}

func TestStripTrailingBacktickPlaceholderAndExistingDefault(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
	root.Flags().String("addr", "127.0.0.1:8080", "HTTP listen address `<host:port>`")
	root.Flags().String("output", "", "Write output to `file`")
	root.Flags().String("ledger", "default.json", "Path to ledger `<path>` (default: next to db)")

	naja.Apply(root, naja.WithWidth(120))

	var out bytes.Buffer
	root.SetOut(&out)

	if err := root.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	text := out.String()
	if strings.Contains(text, "HTTP listen address <host:port>") {
		t.Fatalf("trailing backticked metavar duplicated in description:\n%s", text)
	}

	if strings.Contains(text, "Path to ledger <path>") {
		t.Fatalf("backticked metavar before default duplicated in description:\n%s", text)
	}

	if !strings.Contains(text, "Path to ledger (default: next to db)") {
		t.Fatalf("expected clean ledger line:\n%s", text)
	}

	if !strings.Contains(text, "HTTP listen address [default: 127.0.0.1:8080]") {
		t.Fatalf("expected clean addr line:\n%s", text)
	}

	if !strings.Contains(text, "Write output to file") {
		t.Fatalf("prose backtick word should stay in description:\n%s", text)
	}

	if strings.Contains(text, "[default: default.json]") {
		t.Fatalf("existing (default: ...) should suppress duplicate [default: ...]:\n%s", text)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write(_ []byte) (int, error) { return 0, w.err }

func TestFlagDescriptionCapitalization(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "mytool", Short: "Demo", RunE: noopRunE}
	root.Flags().Bool("quiet", false, "suppress non-error output")
	root.Flags().Bool("ci", false, "read-only check mode")
	root.Flags().String("self", "", "mytool config override")
	root.Flags().String("os", "", "macOS target mode")
	root.Flags().String("file", "", "config.toml path")
	root.Flags().String("raw", "", "--socket path override")

	naja.Apply(root, naja.WithWidth(120))

	var out bytes.Buffer
	root.SetOut(&out)

	if err := root.Help(); err != nil {
		t.Fatalf("Help() error = %v", err)
	}

	text := out.String()
	for _, want := range []string{
		"Suppress non-error output",
		"Read-only check mode",
		"mytool config override",
		"macOS target mode",
		"config.toml path",
		"--socket path override",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("help missing %q:\n%s", want, text)
		}
	}
}

func TestWithHelpErrorReportsWriteFailure(t *testing.T) {
	t.Parallel()

	var gotErr error

	root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
	naja.Apply(root, naja.WithWidth(100), naja.WithHelpError(func(err error) {
		gotErr = err
	}))

	root.SetOut(failingWriter{err: syscall.EPIPE})
	root.SetErr(failingWriter{err: syscall.EPIPE})

	_ = root.Help()

	if !errors.Is(gotErr, syscall.EPIPE) {
		t.Fatalf("WithHelpError got %v, want EPIPE", gotErr)
	}

	if err := root.Usage(); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Usage() got %v, want EPIPE", err)
	}
}
