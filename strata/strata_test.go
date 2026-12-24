package strata_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/zigai/strata"

	"github.com/zigai/naja"
	"github.com/zigai/naja/clitest"
	"github.com/zigai/naja/doctor"
	najastrata "github.com/zigai/naja/strata"
	"github.com/zigai/naja/term"
)

type appConfig struct {
	Host   string        `strata:"host"`
	Port   int           `strata:"port"`
	Token  strata.Secret `strata:"token,secret"`
	Region string        `env:"APP_REGION"      strata:"region"`
}

func (c *appConfig) SetDefaults() {
	c.Host = "localhost"
	c.Port = 8080
	c.Region = "us-east"
}

func (c *appConfig) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}

	return nil
}

func openTestPTY(t *testing.T) (*os.File, *os.File, func()) {
	t.Helper()

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no PTY available: %v", err)
	}

	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = ptmx.Close()

		t.Skipf("TIOCSPTLCK unsupported: %v", err)
	}

	ptyNum, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = ptmx.Close()

		t.Skipf("TIOCGPTN unsupported: %v", err)
	}

	ptsPath := fmt.Sprintf("/dev/pts/%d", ptyNum)

	pts, err := os.OpenFile(ptsPath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = ptmx.Close()

		t.Skipf("open slave PTY %s: %v", ptsPath, err)
	}

	_ = unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80})

	return ptmx, pts, func() {
		_ = pts.Close()
		_ = ptmx.Close()
	}
}

func newTestCLI(
	t *testing.T,
	extraOpts ...strata.Option,
) func() *cobra.Command {
	t.Helper()

	var (
		cfg     appConfig
		binding *najastrata.Binding[appConfig]
	)

	return func() *cobra.Command {
		cfg = appConfig{}

		var jsonOut bool

		root := &cobra.Command{
			Use:   "myapp",
			Short: "Manage demo application",
		}
		root.PersistentFlags().BoolVar(&jsonOut, "json", false, "Emit JSON output")

		opts := append([]strata.Option{
			strata.WithFormats("toml"),
			strata.WithEnvPrefix("MYAPP_"),
		}, extraOpts...)

		binding = najastrata.Bind(root, &cfg, opts...)
		binding.FlagP(root.Flags(), "port", "p", "Listen port")

		serveCmd := &cobra.Command{
			Use:   "serve",
			Short: "Run the demo server",
			Args:  naja.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s:%d\n", cfg.Host, cfg.Port)
				return err
			},
		}

		doctorCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			AppName:    "myapp",
			SupportFix: false,
			JSONFlag:   &jsonOut,
			Collect: func(
				ctx context.Context,
				_ *cobra.Command,
				opts naja.DoctorRunOptions,
			) (doctor.Report, error) {
				snap := najastrata.DoctorForBinding(binding, najastrata.DoctorOptions{
					AppName:   "myapp",
					EnvPrefix: "MYAPP_",
				})
				runner := doctor.NewRunner(snap.Checks...)
				report := doctor.Report{
					Name:    "myapp",
					Version: "1.0.0",
					Checks:  runner.Run(ctx, doctor.RunOptions{Offline: opts.Offline}),
				}
				najastrata.ApplyDoctorSnapshot(&report, snap)

				return report, nil
			},
		})
		najastrata.SkipLoad(doctorCmd)

		root.AddCommand(serveCmd, binding.ConfigCommand())
		naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
		naja.OrderBuiltins(root, doctorCmd)
		naja.Apply(root)

		return root
	}
}

func TestConfigShowTableHistoryJSONAndUnknownKeys(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(
		cfgPath,
		[]byte("host = \"0.0.0.0\"\nhostt = \"typo\"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MYAPP_HOST", "env.example.com")

	newRoot := newTestCLI(t, strata.WithPath(cfgPath))

	t.Run("human table output", func(t *testing.T) {
		res := clitest.Run(t.Context(), newRoot(), "config", "show", "--history")
		if res.ExitCode != naja.ExitOK {
			t.Fatalf("config show exit = %d, stderr = %q", res.ExitCode, res.Stderr)
		}

		wants := []string{
			"KEY",
			"VALUE",
			"SOURCE",
			"───",
			"env.example.com",
			"(overrode)",
			"0.0.0.0",
			"(unset)",
		}
		for _, want := range wants {
			if !strings.Contains(res.Stdout, want) {
				t.Errorf("stdout missing %q:\n%s", want, res.Stdout)
			}
		}

		if !strings.Contains(res.Stderr, "warning:") || !strings.Contains(res.Stderr, "hostt") {
			t.Fatalf("stderr missing unknown key warning: %q", res.Stderr)
		}
	})

	t.Run("local json omits stderr warning", func(t *testing.T) {
		res := clitest.Run(t.Context(), newRoot(), "config", "show", "--json", "--history")
		if res.ExitCode != naja.ExitOK {
			t.Fatalf("config show --json exit = %d, stderr = %q", res.ExitCode, res.Stderr)
		}

		if res.Stderr != "" {
			t.Fatalf("stderr in --json mode should be empty, got %q", res.Stderr)
		}

		var decoded struct {
			Settings []struct {
				Key     string `json:"key"`
				Value   string `json:"value"`
				History []any  `json:"history"`
			} `json:"settings"`
			UnknownKeys []struct {
				Key        string `json:"key"`
				Line       int    `json:"line"`
				Suggestion string `json:"suggestion"`
			} `json:"unknown_keys"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &decoded); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, res.Stdout)
		}

		if len(decoded.Settings) == 0 || len(decoded.UnknownKeys) != 1 ||
			decoded.UnknownKeys[0].Key != "hostt" || decoded.UnknownKeys[0].Line != 2 {
			t.Fatalf("unexpected decoded JSON: %+v", decoded)
		}
	})

	t.Run("root persistent json honored", func(t *testing.T) {
		res := clitest.Run(t.Context(), newRoot(), "--json", "config", "show")
		if res.ExitCode != naja.ExitOK || res.Stderr != "" {
			t.Fatalf("--json config show = (%d, %q, %q)", res.ExitCode, res.Stdout, res.Stderr)
		}

		var decoded map[string]any
		if err := json.Unmarshal([]byte(res.Stdout), &decoded); err != nil {
			t.Fatalf("expected valid JSON stdout, got %q (%v)", res.Stdout, err)
		}
	})
}

func TestBareConfigAndSubcommandsContract(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	newRoot := newTestCLI(t)

	// --config has <path> metavar.
	helpRes := clitest.Run(t.Context(), newRoot(), "--help")
	if helpRes.ExitCode != naja.ExitOK || !strings.Contains(helpRes.Stdout, "--config <path>") {
		t.Fatalf("root help missing --config <path>:\n%s", helpRes.Stdout)
	}

	// Bare config exits 2 with help on stdout and empty stderr.
	bare := clitest.Run(t.Context(), newRoot(), "config")
	if bare.ExitCode != naja.ExitUsage || !strings.Contains(bare.Stdout, "Usage:") ||
		bare.Stderr != "" {
		t.Fatalf("bare config = (%d, %q, %q)", bare.ExitCode, bare.Stdout, bare.Stderr)
	}

	// Bare config --json emits missing_subcommand JSON on stderr.
	bareJSON := clitest.Run(t.Context(), newRoot(), "config", "--json")
	if bareJSON.ExitCode != naja.ExitUsage || bareJSON.Stdout != "" {
		t.Fatalf(
			"bare config --json = (%d, %q, %q)",
			bareJSON.ExitCode,
			bareJSON.Stdout,
			bareJSON.Stderr,
		)
	}

	var errEnv struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(bareJSON.Stderr), &errEnv); err != nil ||
		errEnv.Error.Code != naja.CodeMissingSubcommand {
		t.Fatalf("unexpected bare config --json stderr: %q (%v)", bareJSON.Stderr, err)
	}

	// config init / -f / set / unset / path
	initRes := clitest.Run(t.Context(), newRoot(), "config", "init")
	if initRes.ExitCode != naja.ExitOK || initRes.Stdout != "" ||
		!strings.Contains(initRes.Stderr, "wrote ") {
		t.Fatalf("config init = (%d, %q, %q)", initRes.ExitCode, initRes.Stdout, initRes.Stderr)
	}

	forceInit := clitest.Run(t.Context(), newRoot(), "config", "init", "-f")
	if forceInit.ExitCode != naja.ExitOK || forceInit.Stdout != "" {
		t.Fatalf(
			"config init -f = (%d, %q, %q)",
			forceInit.ExitCode,
			forceInit.Stdout,
			forceInit.Stderr,
		)
	}

	missingSet := clitest.Run(t.Context(), newRoot(), "config", "set", "port")
	if missingSet.ExitCode != naja.ExitUsage ||
		!strings.Contains(missingSet.Stderr, "missing required argument <value>") {
		t.Fatalf("config set missing arg = (%d, %q)", missingSet.ExitCode, missingSet.Stderr)
	}

	setRes := clitest.Run(t.Context(), newRoot(), "config", "set", "port", "9090")
	if setRes.ExitCode != naja.ExitOK || setRes.Stdout != "" ||
		!strings.Contains(setRes.Stderr, ": set port") {
		t.Fatalf("config set = (%d, %q, %q)", setRes.ExitCode, setRes.Stdout, setRes.Stderr)
	}

	unsetRes := clitest.Run(t.Context(), newRoot(), "config", "unset", "port")
	if unsetRes.ExitCode != naja.ExitOK || unsetRes.Stdout != "" ||
		!strings.Contains(unsetRes.Stderr, ": unset port") {
		t.Fatalf("config unset = (%d, %q, %q)", unsetRes.ExitCode, unsetRes.Stdout, unsetRes.Stderr)
	}

	pathRes := clitest.Run(t.Context(), newRoot(), "config", "path")
	if pathRes.ExitCode != naja.ExitOK || strings.TrimSpace(pathRes.Stdout) == "" {
		t.Fatalf("config path = (%d, %q, %q)", pathRes.ExitCode, pathRes.Stdout, pathRes.Stderr)
	}
}

func TestConfigEditNonTTYMissingUnchangedAbortValidationAndSymlink(t *testing.T) {
	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("HOME", t.TempDir())

	newRoot := newTestCLI(t)

	// Missing config file reports helpful config init error.
	missingRes := clitest.Run(t.Context(), newRoot(), "config", "edit")
	if missingRes.ExitCode != naja.ExitError ||
		!strings.Contains(missingRes.Stderr, "config init") {
		t.Fatalf("missing edit = (%d, %q)", missingRes.ExitCode, missingRes.Stderr)
	}

	// Create real target and symlink at user config location.
	realTarget := filepath.Join(t.TempDir(), "real-config.toml")
	initial := "host = \"localhost\"\nport = 8080\n"

	if err := os.WriteFile(realTarget, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	linkDir := filepath.Join(xdgDir, "myapp")
	if err := os.MkdirAll(linkDir, 0o750); err != nil {
		t.Fatal(err)
	}

	linkPath := filepath.Join(linkDir, "config.toml")
	if err := os.Symlink(realTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	// Non-TTY refuses with exit 2.
	nonTTY := clitest.Run(t.Context(), newRoot(), "config", "edit")
	if nonTTY.ExitCode != naja.ExitUsage {
		t.Fatalf("non-TTY edit = (%d, %q)", nonTTY.ExitCode, nonTTY.Stderr)
	}

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	runPTY := func(editorScript string, args ...string) (int, string) {
		scriptPath := filepath.Join(t.TempDir(), "ed.sh")
		if err := os.WriteFile(scriptPath, []byte(editorScript), 0o700); err != nil {
			t.Fatal(err)
		}

		t.Setenv("VISUAL", scriptPath)
		t.Setenv("EDITOR", "")

		var errBuf bytes.Buffer

		fullArgs := append([]string{"config", "edit"}, args...)
		code := naja.ExecuteWithIO(
			t.Context(),
			newRoot(),
			pts,
			pts,
			&errBuf,
			naja.WithArgs(fullArgs),
		)

		return code, errBuf.String()
	}
	_ = ptmx

	// Unchanged buffer prints "No changes made." and exits 0 without rewriting.
	code, errOut := runPTY("#!/bin/sh\nexit 0\n")
	if code != naja.ExitOK || !strings.Contains(errOut, "No changes made.") {
		t.Fatalf("unchanged edit = (%d, %q)", code, errOut)
	}

	// Non-zero editor exit returns error without writing.
	code, _ = runPTY("#!/bin/sh\nprintf 'port = 9999\\n' > \"$1\"\nexit 1\n")
	if code != naja.ExitError {
		t.Fatalf("aborted edit = %d, want 1", code)
	}

	// Invalid edited config (fails Validate) rejects without modifying disk.
	code, _ = runPTY("#!/bin/sh\nprintf 'port = 99999\\n' > \"$1\"\n")
	if code != naja.ExitError {
		t.Fatalf("invalid edit = %d, want 1", code)
	}

	gotBytes, err := os.ReadFile(realTarget)
	if err != nil || string(gotBytes) != initial {
		t.Fatalf("real target modified on failed edits: %q (%v)", string(gotBytes), err)
	}

	// Valid edit writes atomically through symlink target and preserves 0600 mode.
	code, errOut = runPTY("#!/bin/sh\nprintf 'host = \"127.0.0.1\"\\nport = 9091\\n' > \"$1\"\n")
	if code != naja.ExitOK || !strings.Contains(errOut, "updated ") {
		t.Fatalf("valid edit = (%d, %q)", code, errOut)
	}

	gotBytes, err = os.ReadFile(realTarget)
	if err != nil || !strings.Contains(string(gotBytes), "port = 9091") {
		t.Fatalf("real target not updated: %q (%v)", string(gotBytes), err)
	}

	info, err := os.Lstat(linkPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink preserved at %s", linkPath)
	}

	targetInfo, err := os.Stat(realTarget)
	if err != nil || targetInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected target mode 0600 preserved, got %v (%v)", targetInfo.Mode().Perm(), err)
	}
}

func TestDoctorInspectAndBrokenConfigResilience(t *testing.T) {
	t.Run("broken config still runs doctor and reports ConfigInvalid", func(t *testing.T) {
		xdgDir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdgDir)
		t.Setenv("HOME", t.TempDir())
		t.Setenv("MYAPP_HOST", "visible.host")
		t.Setenv("MYAPP_TOKEN", "super-secret-token")

		cfgDir := filepath.Join(xdgDir, "myapp")
		if err := os.MkdirAll(cfgDir, 0o750); err != nil {
			t.Fatal(err)
		}

		cfgFile := filepath.Join(cfgDir, "config.toml")
		if err := os.WriteFile(cfgFile, []byte("port = [broken\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		newRoot := newTestCLI(t)

		res := clitest.Run(t.Context(), newRoot(), "doctor", "--json")
		if res.ExitCode != naja.ExitError {
			t.Fatalf(
				"doctor on broken config = %d, want 1 (stdout=%q, stderr=%q)",
				res.ExitCode,
				res.Stdout,
				res.Stderr,
			)
		}

		if strings.Contains(res.Stdout, "super-secret-token") {
			t.Fatalf("secret leaked in doctor JSON:\n%s", res.Stdout)
		}

		var report struct {
			Paths struct {
				Config []doctor.ConfigPath `json:"config"`
			} `json:"paths"`
			Env        map[string]string `json:"env"`
			EnvSecrets []string          `json:"env_secrets"`
			Checks     []doctor.Check    `json:"checks"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &report); err != nil {
			t.Fatalf("invalid doctor JSON: %v\n%s", err, res.Stdout)
		}

		if len(report.Paths.Config) != 1 || report.Paths.Config[0].Status != doctor.ConfigInvalid {
			t.Fatalf("unexpected paths.config: %+v", report.Paths.Config)
		}

		if report.Env["MYAPP_HOST"] != "visible.host" ||
			!slices.Equal(report.EnvSecrets, []string{"MYAPP_TOKEN"}) {
			t.Fatalf("unexpected env=%v secrets=%v", report.Env, report.EnvSecrets)
		}

		var fileStatus, keysStatus doctor.Status

		for _, c := range report.Checks {
			if c.ID == "config.file" {
				fileStatus = c.Status
			}

			if c.ID == "config.keys" {
				keysStatus = c.Status
			}
		}

		if fileStatus != doctor.StatusFail || keysStatus != doctor.StatusSkip {
			t.Fatalf("checks = %+v, want config.file=fail and config.keys=skip", report.Checks)
		}
	})

	t.Run("unknown keys with file:line and --no-config", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		t.Setenv("EXTRA_ENV_FLAG", "yes")

		cfgPath := filepath.Join(t.TempDir(), "custom.toml")
		if err := os.WriteFile(
			cfgPath,
			[]byte("host = \"ok\"\nhostt = \"typo\"\n"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}

		snap := najastrata.DoctorInspect[appConfig](
			najastrata.DoctorOptions{
				AppName:    "myapp",
				EnvPrefix:  "MYAPP_",
				ConfigPath: cfgPath,
				ExtraEnv:   []string{"EXTRA_ENV_FLAG"},
			},
			strata.WithFormats("toml"),
		)
		if snap.Env["EXTRA_ENV_FLAG"] != "yes" {
			t.Fatalf("expected EXTRA_ENV_FLAG in snap.Env: %+v", snap.Env)
		}

		checks := doctor.NewRunner(snap.Checks...).Run(t.Context(), doctor.RunOptions{})

		var keysCheck doctor.Check

		for _, c := range checks {
			if c.ID == "config.keys" {
				keysCheck = c
			}
		}

		if keysCheck.Status != doctor.StatusWarn ||
			!slices.ContainsFunc(keysCheck.Details, func(d string) bool {
				return strings.Contains(d, fmt.Sprintf(`"hostt" at %s:2`, cfgPath)) &&
					strings.Contains(d, "host")
			}) {
			t.Fatalf("unexpected config.keys check: %+v", keysCheck)
		}

		skipSnap := najastrata.DoctorInspect[appConfig](
			najastrata.DoctorOptions{
				AppName:  "myapp",
				NoConfig: true,
			},
			strata.WithFormats("toml"),
		)
		if len(skipSnap.ConfigPaths) != 1 ||
			skipSnap.ConfigPaths[0].Status != doctor.ConfigSkipped {
			t.Fatalf("unexpected skipped ConfigPaths: %+v", skipSnap.ConfigPaths)
		}

		skipChecks := doctor.NewRunner(skipSnap.Checks...).Run(t.Context(), doctor.RunOptions{})
		for _, c := range skipChecks {
			if c.Status != doctor.StatusSkip {
				t.Fatalf("expected skip under --no-config, got %+v", c)
			}
		}
	})

	t.Run("zero-config missing file reports StatusInfo", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())

		snap := najastrata.DoctorInspect[appConfig](
			najastrata.DoctorOptions{AppName: "myapp"},
			strata.WithFormats("toml"),
		)
		if len(snap.ConfigPaths) != 1 || snap.ConfigPaths[0].Status != doctor.ConfigNotFound {
			t.Fatalf("unexpected ConfigPaths: %+v", snap.ConfigPaths)
		}

		checks := doctor.NewRunner(snap.Checks...).Run(t.Context(), doctor.RunOptions{})
		if checks[0].ID != "config.file" || checks[0].Status != doctor.StatusInfo {
			t.Fatalf("expected config.file StatusInfo, got %+v", checks)
		}
	})
}

func TestContractFullNajaStrataCLI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())

	newRoot := newTestCLI(t)
	clitest.AssertContract(t, newRoot)
}

func TestConflictingConfigFlagsExit2AndDoctorAutoSkip(t *testing.T) {
	cfgHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("HOME", t.TempDir())

	// Broken config on disk must not prevent doctor from running.
	cfgPath := filepath.Join(cfgHome, "myapp", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	if err := os.WriteFile(cfgPath, []byte("port = \"not-an-int\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	newRoot := newTestCLI(t)

	// --config + --no-config must exit 2 (UsageError), not 1.
	conflictRes := clitest.Run(t.Context(), newRoot(), "run", "--config", cfgPath, "--no-config")
	if conflictRes.ExitCode != naja.ExitUsage {
		t.Fatalf(
			"--config + --no-config exit = %d, want 2 (stderr=%q)",
			conflictRes.ExitCode,
			conflictRes.Stderr,
		)
	}

	// doctor must auto-skip eager PersistentPreRunE load and render a full diagnostic report.
	docRes := clitest.Run(t.Context(), newRoot(), "doctor", "--json")
	if docRes.ExitCode != naja.ExitError {
		t.Fatalf(
			"doctor on broken config exit = %d, want 1 (stdout=%q stderr=%q)",
			docRes.ExitCode,
			docRes.Stdout,
			docRes.Stderr,
		)
	}

	if !strings.Contains(docRes.Stdout, `"config.file"`) ||
		!strings.Contains(docRes.Stdout, `"invalid"`) {
		t.Fatalf("doctor stdout missing invalid config report:\n%s", docRes.Stdout)
	}
}

func TestRequireLoadOverridesDiagnosticAutoSkip(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "broken.toml")
	if err := os.WriteFile(cfgPath, []byte("not = [valid\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var cfg appConfig

	root := &cobra.Command{Use: "myapp"}
	logsCmd := &cobra.Command{Use: "logs"}
	serverCmd := &cobra.Command{
		Use: "server",
		RunE: func(_ *cobra.Command, _ []string) error {
			return nil
		},
	}
	logsCmd.AddCommand(serverCmd)
	najastrata.RequireLoad(serverCmd)
	root.AddCommand(logsCmd)

	najastrata.Bind(root, &cfg,
		strata.WithoutFileDiscovery(),
		strata.WithFormats("toml"),
	)

	res := clitest.Run(t.Context(), root, "logs", "server", "--config", cfgPath)
	if res.ExitCode == naja.ExitOK {
		t.Fatalf("expected RequireLoad command to fail on broken config, got exit 0")
	}
}
