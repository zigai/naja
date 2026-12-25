package naja_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/term"
)

var errConnectionRefused = errors.New("connection refused")

type jsonErrPayload struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	} `json:"error"`
}

func TestExecuteBareGroupPrintsHelpOnStdoutAndExits2(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	cfgGroup := &cobra.Command{Use: "config", Short: "Manage configuration"}
	cfgGroup.AddCommand(&cobra.Command{Use: "show", Short: "Show configuration", RunE: noopRunE})
	root.AddCommand(cfgGroup)
	naja.Apply(root)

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
		t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
	}

	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}

	if !strings.Contains(stdout.String(), "Manage configuration") ||
		!strings.Contains(stdout.String(), "show") {
		t.Fatalf("stdout missing group help:\n%s", stdout.String())
	}
}

func TestExecuteBareGroupJSONEmitsStructuredErrorOnStderr(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	root.PersistentFlags().Bool("json", false, "Emit JSON")

	cfgGroup := &cobra.Command{Use: "config", Short: "Manage configuration"}
	cfgGroup.AddCommand(&cobra.Command{Use: "show", Short: "Show configuration", RunE: noopRunE})
	root.AddCommand(cfgGroup)
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs([]string{"config", "--json"}),
	)

	if code != naja.ExitUsage {
		t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
	}

	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}

	var payload jsonErrPayload
	if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
		t.Fatalf("invalid json stderr (%v):\n%s", err, stderr.String())
	}

	if payload.Error.Code != naja.CodeMissingSubcommand ||
		payload.Error.Message != "subcommand required" {
		t.Fatalf("unexpected json error: %+v", payload)
	}

	if payload.Error.Hint != "Run 'app config --help' for details." {
		t.Fatalf("unexpected hint: %q", payload.Error.Hint)
	}
}

func TestExecuteParseErrorHumanAndJSON(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.PersistentFlags().Bool("json", false, "Emit JSON")

		inspect := &cobra.Command{
			Use:   "inspect <file>",
			Short: "Inspect file",
			Args:  cobra.ExactArgs(1),
			RunE:  noopRunE,
		}
		root.AddCommand(inspect)
		naja.Apply(root)

		return root
	}

	t.Run("human missing arg", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"inspect"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}

		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}

		wantParts := []string{
			"app: accepts 1 arg(s), received 0",
			"\n\nUsage: app inspect <file> [flags]\n\n",
			"Run 'app inspect --help' for details.\n",
		}
		for _, part := range wantParts {
			if !strings.Contains(stderr.String(), part) {
				t.Errorf("stderr missing %q:\n%s", part, stderr.String())
			}
		}
	})

	t.Run("json unknown flag before --json", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"inspect", "--bogus", "--json"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}

		if stdout.Len() != 0 {
			t.Fatalf("stdout = %q, want empty", stdout.String())
		}

		var payload jsonErrPayload
		if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json stderr (%v):\n%s", err, stderr.String())
		}

		if payload.Error.Code != naja.CodeInvalidArgument ||
			!strings.Contains(payload.Error.Message, "unknown flag: --bogus") {
			t.Fatalf("unexpected payload: %+v", payload)
		}
	})
}

func TestExecuteFormatFlagAndPreSubcommandJSONDetection(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		formatVal := "table"
		root.PersistentFlags().Var(
			naja.NewEnumValue(&formatVal, []string{"table", "json", "yaml"}, nil),
			"format",
			"Output format",
		)

		sub := &cobra.Command{
			Use:   "list",
			Short: "List items",
			RunE: func(_ *cobra.Command, _ []string) error {
				return &naja.DomainError{
					Code: "upstream_unavailable",
					Err:  errConnectionRefused,
					Hint: "Retry later.",
				}
			},
		}
		sub.Flags().Bool("json", false, "Emit JSON")
		root.AddCommand(sub)
		naja.Apply(root)

		return root
	}

	t.Run("format json with unknown flag", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"list", "--bogus", "--format", "json"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}

		var payload jsonErrPayload
		if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json stderr (%v): %s", err, stderr.String())
		}

		if payload.Error.Code != naja.CodeInvalidArgument {
			t.Fatalf("code = %q, want %q", payload.Error.Code, naja.CodeInvalidArgument)
		}
	})

	t.Run("format json overridden by later format table", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"list", "--format=json", "--bogus", "--format=table"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}

		if strings.HasPrefix(strings.TrimSpace(stderr.String()), "{") {
			t.Fatalf("expected human error when overridden to table:\n%s", stderr.String())
		}
	})

	t.Run("DomainError with custom code and hint in JSON", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"list", "--format=json"}),
		)
		if code != naja.ExitError {
			t.Fatalf("exit = %d, want %d", code, naja.ExitError)
		}

		var payload jsonErrPayload
		if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json stderr (%v): %s", err, stderr.String())
		}

		if payload.Error.Code != "upstream_unavailable" ||
			payload.Error.Message != "connection refused" ||
			payload.Error.Hint != "Retry later." {
			t.Fatalf("unexpected payload: %+v", payload)
		}
	})

	t.Run("non-persistent local --json on root does not affect subcommand", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.Flags().Bool("json", false, "Emit JSON")

		sub := &cobra.Command{Use: "sub", Short: "Subcommand", RunE: noopRunE}
		root.AddCommand(sub)
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"sub", "--bogus", "--json"}),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}

		if strings.HasPrefix(strings.TrimSpace(stderr.String()), "{") {
			t.Fatalf("local root --json must not enable JSON on subcommand:\n%s", stderr.String())
		}
	})

	t.Run("DomainError defaults empty code to internal_error", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				return &naja.DomainError{Err: errConnectionRefused, Hint: "Check server."}
			},
		}
		root.Flags().Bool("json", false, "Emit JSON")
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs([]string{"--json"}),
		)
		if code != naja.ExitError {
			t.Fatalf("exit = %d, want %d", code, naja.ExitError)
		}

		var payload jsonErrPayload
		if err := json.Unmarshal(stderr.Bytes(), &payload); err != nil {
			t.Fatalf("invalid json: %v", err)
		}

		if payload.Error.Code != naja.CodeInternalError || payload.Error.Hint != "Check server." {
			t.Fatalf("unexpected payload: %+v", payload)
		}
	})
}

func TestExecuteVersionJSONAcceptsBoolForms(t *testing.T) {
	t.Parallel()

	cases := []struct {
		args     []string
		wantJSON bool
	}{
		{args: []string{"--version", "--json=1"}, wantJSON: true},
		{args: []string{"--version", "--json=TRUE"}, wantJSON: true},
		{args: []string{"--version", "--json", "--json=0"}, wantJSON: false},
		{args: []string{"--version", "--json", "--json=FALSE"}, wantJSON: false},
	}

	for _, tc := range cases {
		root := &cobra.Command{Use: "app", Short: "Demo CLI", RunE: noopRunE}
		root.Flags().Bool("json", false, "Emit JSON")
		naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs(tc.args),
		)
		if code != naja.ExitOK || json.Valid(stdout.Bytes()) != tc.wantJSON {
			t.Errorf("%v = (%d, %q, %q)", tc.args, code, stdout.String(), stderr.String())
		}
	}
}

func TestExecuteDomainErrorExits1WithoutUsage(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{
		Use:   "app",
		Short: "Demo CLI",
		RunE: func(_ *cobra.Command, _ []string) error {
			return errConnectionRefused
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
		naja.WithArgs(nil),
	)

	if code != naja.ExitError {
		t.Fatalf("exit = %d, want %d", code, naja.ExitError)
	}

	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}

	if stderr.String() != "app: connection refused\n" {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "app: connection refused\n")
	}

	if strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("domain error must not print Usage:\n%s", stderr.String())
	}
}

func TestWithArgsNilDoesNotFallBackToOSArgs(t *testing.T) {
	origArgs := os.Args
	os.Args = []string{"app", "--unexpected-os-arg"}

	defer func() {
		os.Args = origArgs
	}()

	root := &cobra.Command{
		Use:  "app",
		Args: cobra.NoArgs,
		RunE: noopRunE,
	}
	naja.Apply(root)

	var stdout, stderr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&stdout,
		&stderr,
		naja.WithArgs(nil),
	)
	if code != naja.ExitOK {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, stderr.String())
	}
}

func TestExecuteCanceledAndBrokenPipeAndExitCode(t *testing.T) {
	t.Parallel()

	t.Run("context canceled exits 130", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		root := &cobra.Command{
			Use: "app",
			RunE: func(cmd *cobra.Command, _ []string) error {
				return cmd.Context().Err()
			},
		}
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		code := naja.ExecuteWithIO(
			ctx,
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs(nil),
		)
		if code != naja.ExitSIGINT {
			t.Fatalf("exit = %d, want %d", code, naja.ExitSIGINT)
		}

		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("broken pipe policy 141 and 0", func(t *testing.T) {
		t.Parallel()

		wrapped := fmt.Errorf("write output: %w", syscall.EPIPE)
		if !naja.IsBrokenPipe(wrapped) {
			t.Fatal("IsBrokenPipe returned false for wrapped EPIPE")
		}

		for _, tc := range []struct {
			policy naja.SIGPIPEPolicy
			want   int
		}{
			{policy: naja.SIGPIPEExit141, want: naja.ExitSIGPIPE},
			{policy: naja.SIGPIPEExitZero, want: naja.ExitOK},
		} {
			root := &cobra.Command{
				Use: "app",
				RunE: func(_ *cobra.Command, _ []string) error {
					return wrapped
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
				naja.WithArgs(nil),
				naja.WithSIGPIPEPolicy(tc.policy),
			)
			if code != tc.want {
				t.Fatalf("policy %d exit = %d, want %d", tc.policy, code, tc.want)
			}

			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		}
	})

	t.Run("NonInteractiveEdit maps to exit 2", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				return term.ErrNonInteractiveEdit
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
			naja.WithArgs(nil),
		)
		if code != naja.ExitUsage {
			t.Fatalf("exit = %d, want %d", code, naja.ExitUsage)
		}
	})

	t.Run("ExitErrorWithCode supports custom silent code", func(t *testing.T) {
		t.Parallel()

		root := &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				return naja.ExitErrorWithCode(3, nil)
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
			naja.WithArgs(nil),
		)
		if code != 3 {
			t.Fatalf("exit = %d, want 3", code)
		}

		if stderr.Len() != 0 {
			t.Fatalf("stderr = %q, want empty", stderr.String())
		}
	})
}

func TestExecuteSignalsGraceDoubleCtrlCSIGTERMPanicAndChildSIGPIPE(t *testing.T) {
	t.Run("child process does not inherit SIG_IGN for SIGPIPE", func(t *testing.T) {
		root := &cobra.Command{
			Use: "app",
			RunE: func(cmd *cobra.Command, _ []string) error {
				// yes | head -n 1 hangs or prints write error if SIGPIPE is SIG_IGN.
				child := exec.CommandContext(cmd.Context(), "/bin/sh", "-c", "yes | head -n 1")

				out, err := child.Output()
				if err != nil {
					return err
				}

				if strings.TrimSpace(string(out)) != "y" {
					return fmt.Errorf("unexpected output %q", out)
				}

				return nil
			},
		}
		naja.Apply(root)

		code := naja.Execute(t.Context(), root, naja.WithArgs(nil))
		if code != naja.ExitOK {
			t.Fatalf("Execute exit = %d, want 0", code)
		}
	})

	t.Run("panic restores guard and cleanup once", func(t *testing.T) {
		var cleanups atomic.Int32

		root := &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				panic("boom")
			},
		}
		naja.Apply(root)

		var stdout, stderr bytes.Buffer

		defer func() {
			r := recover()
			if r == nil {
				t.Fatal("expected panic to propagate")
			}

			if cleanups.Load() != 1 {
				t.Fatalf("cleanup count = %d, want 1", cleanups.Load())
			}
		}()

		naja.ExecuteWithIO(
			t.Context(),
			root,
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs(nil),
			naja.WithGuard(term.NewGuard(&stderr)),
			naja.WithCleanup(func() {
				cleanups.Add(1)
			}),
		)
	})

	runHelper := func(t *testing.T, mode string) (*exec.Cmd, io.ReadCloser, *bytes.Buffer) {
		t.Helper()

		cmd := exec.CommandContext(
			t.Context(),
			os.Args[0],
			"-test.run=^TestExecuteSignalHelper$",
		)

		cmd.Env = append(os.Environ(), "NAJA_SIGNAL_HELPER="+mode)

		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe error = %v", err)
		}

		var stderrBuf bytes.Buffer

		cmd.Stderr = &stderrBuf

		if err := cmd.Start(); err != nil {
			t.Fatalf("Start helper error = %v", err)
		}

		ready := make([]byte, len("READY\n"))
		if _, err := io.ReadFull(stdoutPipe, ready); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()

			t.Fatalf("wait READY (%s): %v (stderr=%q)", mode, err, stderrBuf.String())
		}

		return cmd, stdoutPipe, &stderrBuf
	}

	t.Run("first SIGINT prints grace notice and drains", func(t *testing.T) {
		cmd, stdoutPipe, stderrBuf := runHelper(t, "sigint_drain")
		_ = stdoutPipe.Close()

		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}

		err := cmd.Wait()

		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != naja.ExitSIGINT {
			t.Fatalf("exit = %v, want %d (stderr=%q)", err, naja.ExitSIGINT, stderrBuf.String())
		}

		if !strings.Contains(stderrBuf.String(), "Gracefully stopping...") {
			t.Fatalf("stderr missing grace notice: %q", stderrBuf.String())
		}
	})

	t.Run("double Ctrl-C forces exit after cleanup", func(t *testing.T) {
		cmd, stdoutPipe, stderrBuf := runHelper(t, "double_sigint")

		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("send first SIGINT: %v", err)
		}

		time.Sleep(40 * time.Millisecond)

		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("send second SIGINT: %v", err)
		}

		rest, _ := io.ReadAll(stdoutPipe)
		err := cmd.Wait()

		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != naja.ExitSIGINT {
			t.Fatalf("exit = %v, want %d (stderr=%q)", err, naja.ExitSIGINT, stderrBuf.String())
		}

		if !strings.Contains(string(rest), "CLEANUP") {
			t.Fatalf("expected CLEANUP before forced exit, got stdout=%q", string(rest))
		}
	})

	t.Run("grace timeout forces exit after cleanup", func(t *testing.T) {
		cmd, stdoutPipe, stderrBuf := runHelper(t, "grace_timeout")

		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}

		rest, _ := io.ReadAll(stdoutPipe)
		err := cmd.Wait()

		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != naja.ExitSIGINT {
			t.Fatalf("exit = %v, want %d (stderr=%q)", err, naja.ExitSIGINT, stderrBuf.String())
		}

		if !strings.Contains(string(rest), "CLEANUP") {
			t.Fatalf("expected CLEANUP before grace timeout exit, got stdout=%q", string(rest))
		}
	})

	t.Run("SIGTERM exits 143 on cancellation", func(t *testing.T) {
		cmd, stdoutPipe, stderrBuf := runHelper(t, "sigterm")
		_ = stdoutPipe.Close()

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}

		err := cmd.Wait()

		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != naja.ExitSIGTERM {
			t.Fatalf("exit = %v, want %d (stderr=%q)", err, naja.ExitSIGTERM, stderrBuf.String())
		}
	})

	t.Run("SIGTERM exits 0 when RunE drains cleanly", func(t *testing.T) {
		cmd, stdoutPipe, stderrBuf := runHelper(t, "sigterm_clean_drain")
		_ = stdoutPipe.Close()

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("send SIGTERM: %v", err)
		}

		if err := cmd.Wait(); err != nil {
			t.Fatalf("expected exit 0 on clean drain, got %v (stderr=%q)", err, stderrBuf.String())
		}
	})

	for _, tc := range []struct {
		name string
		mode string
		sig  os.Signal
		want int
	}{
		{name: "SIGINT", mode: "clean_signal_exit", sig: os.Interrupt, want: naja.ExitOK},
		{name: "SIGTERM", mode: "clean_signal_exit", sig: syscall.SIGTERM, want: naja.ExitOK},
		{
			name: "sibling command",
			mode: "clean_signal_exit_sibling",
			sig:  os.Interrupt,
			want: naja.ExitSIGINT,
		},
		{
			name: "canceled error",
			mode: "clean_signal_exit_canceled",
			sig:  os.Interrupt,
			want: naja.ExitSIGINT,
		},
	} {
		t.Run("clean signal exit "+tc.name, func(t *testing.T) {
			cmd, stdoutPipe, stderrBuf := runHelper(t, tc.mode)
			_ = stdoutPipe.Close()

			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("send %v: %v", tc.sig, err)
			}

			_ = cmd.Wait()

			if got := cmd.ProcessState.ExitCode(); got != tc.want {
				t.Fatalf("exit = %d, want %d (stderr=%q)", got, tc.want, stderrBuf.String())
			}
		})
	}

	for _, tc := range []struct {
		mode string
		want int
	}{
		{mode: "sigpipe_141", want: naja.ExitSIGPIPE},
		{mode: "sigpipe_zero", want: naja.ExitOK},
	} {
		t.Run("real SIGPIPE signal "+tc.mode, func(t *testing.T) {
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe error = %v", err)
			}

			_ = pr.Close()
			defer func() { _ = pw.Close() }()

			cmd := exec.CommandContext(
				t.Context(),
				os.Args[0],
				"-test.run=^TestExecuteSignalHelper$",
			)

			cmd.Env = append(os.Environ(), "NAJA_SIGNAL_HELPER="+tc.mode)
			cmd.Stdout = pw

			var stderrBuf bytes.Buffer

			cmd.Stderr = &stderrBuf

			err = cmd.Run()
			if tc.want == 0 {
				if err != nil {
					t.Fatalf("expected exit 0, got %v (stderr=%q)", err, stderrBuf.String())
				}

				return
			}

			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != tc.want {
				t.Fatalf("exit = %v, want %d (stderr=%q)", err, tc.want, stderrBuf.String())
			}

			if stderrBuf.Len() != 0 {
				t.Fatalf("stderr = %q, want empty on SIGPIPE", stderrBuf.String())
			}
		})
	}
}

func TestExecuteSignalHelper(t *testing.T) {
	mode := os.Getenv("NAJA_SIGNAL_HELPER")
	if mode == "" {
		return
	}

	var opts []naja.ExecOption

	opts = append(opts, naja.WithArgs(nil), naja.WithGuard(term.NewGuard(os.Stderr)))

	var root *cobra.Command

	switch mode {
	case "sigint_drain":
		root = &cobra.Command{
			Use: "app",
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, _ = fmt.Fprintln(os.Stdout, "READY")

				<-cmd.Context().Done()

				return cmd.Context().Err()
			},
		}
	case "double_sigint":
		opts = append(opts, naja.WithShutdownGrace(time.Second), naja.WithCleanup(func() {
			_, _ = fmt.Fprintln(os.Stdout, "CLEANUP")
		}))
		root = &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				_, _ = fmt.Fprintln(os.Stdout, "READY")

				select {}
			},
		}
	case "grace_timeout":
		opts = append(opts, naja.WithShutdownGrace(40*time.Millisecond), naja.WithCleanup(func() {
			_, _ = fmt.Fprintln(os.Stdout, "CLEANUP")
		}))
		root = &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				_, _ = fmt.Fprintln(os.Stdout, "READY")

				select {}
			},
		}
	case "sigterm":
		root = &cobra.Command{
			Use: "app",
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, _ = fmt.Fprintln(os.Stdout, "READY")

				<-cmd.Context().Done()

				return cmd.Context().Err()
			},
		}
	case "sigterm_clean_drain":
		root = &cobra.Command{
			Use: "app",
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, _ = fmt.Fprintln(os.Stdout, "READY")

				<-cmd.Context().Done()

				return nil
			},
		}
	case "clean_signal_exit", "clean_signal_exit_sibling", "clean_signal_exit_canceled":
		opts = append(opts, naja.WithSIGTERMExit143())
		run := func(cmd *cobra.Command, _ []string) error {
			_, _ = fmt.Fprintln(os.Stdout, "READY")

			<-cmd.Context().Done()

			if mode == "clean_signal_exit_canceled" {
				return cmd.Context().Err()
			}

			return nil
		}
		daemon := &cobra.Command{Use: "daemon", RunE: run}
		sibling := &cobra.Command{Use: "sibling", RunE: run}

		naja.AllowCleanSignalExit(daemon)

		root = &cobra.Command{Use: "app"}
		root.AddCommand(daemon, sibling)

		target := "daemon"
		if mode == "clean_signal_exit_sibling" {
			target = "sibling"
		}

		opts = append(opts, naja.WithArgs([]string{target}))
	case "sigpipe_141", "sigpipe_zero":
		if mode == "sigpipe_zero" {
			opts = append(opts, naja.WithSIGPIPEPolicy(naja.SIGPIPEExitZero))
		}

		root = &cobra.Command{
			Use: "app",
			RunE: func(_ *cobra.Command, _ []string) error {
				// Write to broken stdout pipe and deliberately ignore EPIPE so exit code must come
				// from SIGPIPE delivery rather than returned error.
				_, _ = os.Stdout.WriteString("broken-pipe\n")

				return nil
			},
		}
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}

	naja.Apply(root)
	os.Exit(naja.Execute(context.Background(), root, opts...))
}
