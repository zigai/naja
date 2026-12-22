package doctor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zigai/naja/doctor"
)

func TestVerdictSummaryAndExitCode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		statuses []doctor.Status
		verdict  string
		exit     int
	}{
		{
			name:     "all clean",
			statuses: []doctor.Status{doctor.StatusOK, doctor.StatusInfo, doctor.StatusSkip},
			verdict:  "No problems found.",
			exit:     0,
		},
		{
			name:     "warnings only",
			statuses: []doctor.Status{doctor.StatusOK, doctor.StatusWarn, doctor.StatusWarn},
			verdict:  "No failures; 2 warnings.",
			exit:     0,
		},
		{
			name:     "one failure",
			statuses: []doctor.Status{doctor.StatusFail},
			verdict:  "1 failure needs attention.",
			exit:     1,
		},
		{
			name:     "failure and warnings",
			statuses: []doctor.Status{doctor.StatusFail, doctor.StatusWarn, doctor.StatusWarn},
			verdict:  "1 failure and 2 warnings need attention.",
			exit:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var checks []doctor.Check
			for i, st := range tc.statuses {
				checks = append(checks, doctor.Check{
					ID:      "test.c",
					Group:   "Test",
					Status:  st,
					Message: strings.Repeat("x", i+1),
				})
			}

			r := doctor.Report{Checks: checks}
			if got := r.Verdict(); got != tc.verdict {
				t.Fatalf("Verdict() = %q, want %q", got, tc.verdict)
			}

			if got := doctor.ExitCode(r); got != tc.exit {
				t.Fatalf("ExitCode() = %d, want %d", got, tc.exit)
			}
		})
	}
}

func TestCheckPathCopies(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	dir3 := t.TempDir()

	t.Run("not found returns info", func(t *testing.T) {
		t.Setenv("PATH", dir1)

		c := doctor.CheckPathCopies("mytool")
		if c.ID != "install.path" || c.Status != doctor.StatusInfo {
			t.Fatalf("unexpected check: %+v", c)
		}
	})

	bin1 := filepath.Join(dir1, "mytool")
	if err := os.WriteFile(bin1, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write bin1: %v", err)
	}

	// Non-executable file in dir3 should be ignored.
	nonExec := filepath.Join(dir3, "mytool")
	if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
		t.Fatalf("write nonExec: %v", err)
	}

	// Symlink in dir2 pointing to bin1 should deduplicate to 1 copy.
	symlink := filepath.Join(dir2, "mytool")
	if err := os.Symlink(bin1, symlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Run("single copy plus symlink deduplicates to ok", func(t *testing.T) {
		t.Setenv("PATH", strings.Join([]string{dir1, dir2, dir3}, string(os.PathListSeparator)))

		c := doctor.CheckPathCopies("mytool")
		if c.Status != doctor.StatusOK {
			t.Fatalf("status = %q, want ok (check=%+v)", c.Status, c)
		}

		if !strings.Contains(c.Message, bin1) {
			t.Fatalf("message = %q, want path %q", c.Message, bin1)
		}
	})

	// Replace symlink in dir2 with a distinct executable copy.
	if err := os.Remove(symlink); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}

	bin2 := filepath.Join(dir2, "mytool")
	if err := os.WriteFile(bin2, []byte("#!/bin/sh\necho 2\n"), 0o755); err != nil {
		t.Fatalf("write bin2: %v", err)
	}

	t.Run("two distinct copies returns warn in PATH order", func(t *testing.T) {
		t.Setenv("PATH", strings.Join([]string{dir1, dir2, dir3}, string(os.PathListSeparator)))

		c := doctor.CheckPathCopies("mytool")
		if c.Status != doctor.StatusWarn {
			t.Fatalf("status = %q, want warn", c.Status)
		}

		if len(c.Details) != 2 || c.Details[0] != bin1 || c.Details[1] != bin2 {
			t.Fatalf("details = %v, want [%s %s]", c.Details, bin1, bin2)
		}

		if c.Fix == nil || c.Fix.Manual == "" {
			t.Fatalf("expected manual fix for duplicate copies: %+v", c)
		}
	})
}

func TestRenderTextFormattingColorsAndWrapping(t *testing.T) {
	t.Parallel()

	report := sampleReport()

	t.Run("piped plain text has no ANSI and does not wrap", func(t *testing.T) {
		t.Parallel()

		var buf bytes.Buffer

		err := doctor.RenderText(&buf, report, doctor.RenderOptions{
			Color:   new(false),
			TTY:     new(false),
			HomeDir: "/home/alice",
		})
		if err != nil {
			t.Fatalf("RenderText error = %v", err)
		}

		out := buf.String()
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("piped output must not contain ANSI escapes:\n%s", out)
		}

		wantSubstrings := []string{
			"app 1.4.2 (3f2c1ab, 2026-09-28) linux/amd64",
			"executable  ~/.local/bin/app (cargo)",
			"config      ./.app.toml (not found)",
			"~/.config/work.toml (loaded, via APP_CONFIG)",
			"cache       ~/.cache/app",
			"APP_CONFIG=~/.config/work.toml",
			"APP_TOKEN (set)",
			"ok    path",
			"warn  keys",
			"fail  dir",
			"chmod u+rwx ~/.cache/app (or: app doctor --fix)",
			"skip  registry",
			"1 failure and 1 warning need attention.",
			"1 ok, 1 info, 1 warn, 1 fail, 1 skip",
		}
		for _, want := range wantSubstrings {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}

		// Unused log/data/state dirs are omitted.
		if strings.Contains(out, "  log ") || strings.Contains(out, "  data ") {
			t.Errorf("unused dirs must be omitted:\n%s", out)
		}
	})

	t.Run("TTY colors only status words and wraps with hanging indent", func(t *testing.T) {
		t.Parallel()

		longReport := doctor.Report{
			Name:    "app",
			Version: "1.0.0",
			Checks: []doctor.Check{
				{
					ID:      "install.path",
					Group:   "Install",
					Status:  doctor.StatusOK,
					Message: "Single copy installed cleanly",
				},
				{
					ID:      "deps.gpg",
					Group:   "Deps",
					Status:  doctor.StatusInfo,
					Message: "Configured signer observed without signing",
				},
				{
					ID:      "config.keys",
					Group:   "Config",
					Status:  doctor.StatusWarn,
					Message: "Multiple unknown configuration keys detected in user file",
					Fix: &doctor.Fix{
						Manual: "Rename deprecated keys to their canonical names in your configuration file",
					},
				},
				{
					ID:      "cache.dir",
					Group:   "Cache",
					Status:  doctor.StatusFail,
					Message: "Cache directory not writable",
				},
				{
					ID:      "network.api",
					Group:   "Network",
					Status:  doctor.StatusSkip,
					Message: "--offline",
				},
			},
		}

		var buf bytes.Buffer

		err := doctor.RenderText(&buf, longReport, doctor.RenderOptions{
			Color:   new(true),
			TTY:     new(true),
			Width:   52,
			HomeDir: "/home/alice",
		})
		if err != nil {
			t.Fatalf("RenderText error = %v", err)
		}

		out := buf.String()

		wantColors := []string{
			"\x1b[32mok\x1b[0m",
			"\x1b[94minfo\x1b[0m",
			"\x1b[33mwarn\x1b[0m",
			"\x1b[31mfail\x1b[0m",
			"\x1b[90mskip\x1b[0m",
		}
		for _, seq := range wantColors {
			if !strings.Contains(out, seq) {
				t.Errorf("missing status color %q in:\n%s", seq, out)
			}
		}

		// Verify wrapped continuation lines stay within width 52 (ignoring ANSI codes).
		foundWrappedFix := false

		for line := range strings.SplitSeq(out, "\n") {
			plain := stripANSI(line)
			if strings.HasPrefix(plain, "             ") &&
				strings.Contains(plain, "configuration") {
				foundWrappedFix = true
			}

			if utf8.RuneCountInString(plain) > 52 {
				t.Errorf(
					"TTY wrapped line exceeds width 52 (len=%d): %q",
					utf8.RuneCountInString(plain),
					plain,
				)
			}
		}

		if !foundWrappedFix {
			t.Errorf("expected hanging-indent wrapped fix line in:\n%s", out)
		}
	})
}

func TestRenderJSONMatchesSchemaAndOmitsEmptyOptionals(t *testing.T) {
	t.Parallel()

	report := sampleReport()
	report.Env["APP_LITERAL"] = "set"

	var buf bytes.Buffer
	if err := doctor.RenderJSON(&buf, report); err != nil {
		t.Fatalf("RenderJSON error = %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("invalid json (%v):\n%s", err, buf.String())
	}

	if decoded["verdict"] != "1 failure and 1 warning need attention." {
		t.Fatalf("verdict = %v", decoded["verdict"])
	}

	// Secret stays in env_secrets while literal "set" remains in env without collision.
	envMap, ok := decoded["env"].(map[string]any)
	if !ok || envMap["APP_LITERAL"] != "set" {
		t.Fatalf("unexpected env map: %#v", decoded["env"])
	}

	if _, leaked := envMap["APP_TOKEN"]; leaked {
		t.Fatalf("secret leaked into env map: %#v", envMap)
	}

	secrets, ok := decoded["env_secrets"].([]any)
	if !ok || len(secrets) != 1 || secrets[0] != "APP_TOKEN" {
		t.Fatalf("unexpected env_secrets: %#v", decoded["env_secrets"])
	}

	// Minimal report omits empty optional paths, env, env_secrets, fixes, and emits [] for checks.
	var minimal bytes.Buffer
	if err := doctor.RenderJSON(&minimal, doctor.Report{Version: "0.1.0"}); err != nil {
		t.Fatalf("RenderJSON minimal error = %v", err)
	}

	var minDecoded map[string]any
	if err := json.Unmarshal(minimal.Bytes(), &minDecoded); err != nil {
		t.Fatalf("invalid minimal json: %v", err)
	}

	for _, omitted := range []string{"paths", "env", "env_secrets", "fixes"} {
		if _, present := minDecoded[omitted]; present {
			t.Errorf("minimal report should omit %q:\n%s", omitted, minimal.String())
		}
	}

	checks, ok := minDecoded["checks"].([]any)
	if !ok || len(checks) != 0 {
		t.Errorf("checks should be empty JSON array [], got %#v", minDecoded["checks"])
	}
}

func sampleReport() doctor.Report {
	return doctor.Report{
		Name:    "app",
		Version: "1.4.2",
		Build: doctor.BuildInfo{
			Commit: "3f2c1ab",
			Date:   "2026-09-28",
			Target: "linux/amd64",
		},
		Install: doctor.InstallInfo{
			Executable: "/home/alice/.local/bin/app",
			Method:     "cargo",
		},
		Paths: &doctor.Paths{
			Config: []doctor.ConfigPath{
				{Path: "./.app.toml", Status: doctor.ConfigNotFound},
				{
					Path:   "/home/alice/.config/work.toml",
					Status: doctor.ConfigLoaded,
					Source: "APP_CONFIG",
				},
			},
			Cache: "/home/alice/.cache/app",
		},
		Env: map[string]string{
			"APP_CONFIG": "/home/alice/.config/work.toml",
		},
		EnvSecrets: []string{"APP_TOKEN"},
		Checks: []doctor.Check{
			{
				ID:      "install.path",
				Group:   "Install",
				Status:  doctor.StatusOK,
				Message: "/home/alice/.local/bin/app, no other copies on PATH",
			},
			{
				ID:      "config.keys",
				Group:   "Config",
				Status:  doctor.StatusWarn,
				Message: "1 unknown key",
				Details: []string{`"color" at /home/alice/.config/work.toml:4`},
				Fix:     &doctor.Fix{Manual: `Rename "color" to "color"`},
			},
			{
				ID:      "dependencies.gpg",
				Group:   "Dependencies",
				Status:  doctor.StatusInfo,
				Message: "Configured signer found; signing not exercised",
			},
			{
				ID:      "cache.dir",
				Group:   "Cache",
				Status:  doctor.StatusFail,
				Message: "/home/alice/.cache/app is not writable",
				Fix: &doctor.Fix{
					Command:   "chmod u+rwx /home/alice/.cache/app",
					Automatic: true,
				},
			},
			{
				ID:      "network.registry",
				Group:   "Network",
				Status:  doctor.StatusSkip,
				Message: "--offline",
				Needs:   "",
			},
		},
	}
}

func stripANSI(s string) string {
	var b strings.Builder

	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}

			if i < len(s) {
				i++
			}

			continue
		}

		b.WriteByte(s[i])
		i++
	}

	return b.String()
}

func TestRenderTextEscapesUntrustedOutputAndPreservesStatusColors(t *testing.T) {
	t.Parallel()

	report := doctor.Report{
		Name:    "app\x1b]0;pwn\x07",
		Version: "1.0.0\nspoof",
		Build: doctor.BuildInfo{
			Commit: "abc\t123",
			Date:   "2026-01-01\rX",
			Target: "linux/amd64\u202e",
		},
		Install: doctor.InstallInfo{
			Executable: "/home/alice/bin/app\x1b[2J",
			Method:     "dev\x00",
		},
		Paths: &doctor.Paths{
			Config: []doctor.ConfigPath{{
				Path:   "/home/alice/.config/evil\n.toml",
				Status: doctor.ConfigLoaded,
				Source: "ENV\u2066",
			}},
			Data:       "/home/alice/data\x1b[31m",
			DataSource: "XDG\x08",
		},
		Env: map[string]string{
			"KEY\x1b[31m": "/home/alice/val\nline",
		},
		EnvSecrets: []string{"SEC\x07"},
		Checks: []doctor.Check{{
			ID:      "grp.chk\x1b[2J",
			Group:   "Grp\nInjected",
			Status:  doctor.StatusWarn,
			Message: "/home/alice/dir\x1b[31m\nbad\u202e",
			Details: []string{"detail\t\u0085caf\xe9\x01"},
			Fix: &doctor.Fix{
				Command:   "rm /home/alice/bad\x1b[0m",
				Automatic: true,
			},
		}},
	}

	var buf bytes.Buffer

	err := doctor.RenderText(&buf, report, doctor.RenderOptions{
		Color:   new(true),
		TTY:     new(false),
		HomeDir: "/home/alice",
		AppName: "app\x1b[31m",
	})
	if err != nil {
		t.Fatalf("RenderText error = %v", err)
	}

	out := buf.String()

	// Status SGR color for warn must be preserved.
	if !strings.Contains(out, "\x1b[33mwarn\x1b[0m") {
		t.Fatalf("expected status SGR color in output:\n%s", out)
	}

	// Stripping only known status SGR leaves zero raw ESC, CR, bidi, or C1 runes.
	withoutStatusColors := strings.ReplaceAll(out, "\x1b[33mwarn\x1b[0m", "warn")
	for _, forbidden := range []string{"\x1b", "\r", "\x07", "\x00", "\u202e", "\u2066", "\u0085"} {
		if strings.Contains(withoutStatusColors, forbidden) {
			t.Errorf("untrusted sequence %q leaked into output:\n%s", forbidden, out)
		}
	}

	// Path abbreviation happens before escaping; invalid UTF-8 adjacent to control survives.
	for _, want := range []string{
		`app\x1b]0;pwn\a 1.0.0\nspoof (abc\t123, 2026-01-01\rX) linux/amd64\u202e`,
		`~/bin/app\x1b[2J (dev\x00)`,
		`~/.config/evil\n.toml (loaded, via ENV\u2066)`,
		`~/data\x1b[31m (via XDG\b)`,
		`KEY\x1b[31m=~/val\nline`,
		`SEC\a (set)`,
		`Grp\nInjected`,
		`chk\x1b[2J`,
		`~/dir\x1b[31m\nbad\u202e`,
		"detail\\t\\x85caf\xe9\\x01",
		`rm ~/bad\x1b[0m (or: app\x1b[31m doctor --fix)`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunnerOrderingNeedsOfflineCycleAndIsolation(t *testing.T) {
	t.Parallel()

	t.Run("canonical group order, intra-group order, enabled, and isolation", func(t *testing.T) {
		t.Parallel()

		disabledRan := false
		runner := doctor.NewRunner(
			doctor.CheckSpec{
				ID:    "smoke.e2e",
				Group: doctor.GroupSmoke,
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "ok"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "beta.one",
				Group: "Beta",
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "b1"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "alpha.one",
				Group: "Alpha",
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "a1"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "beta.two",
				Group: "Beta",
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{
						Status:  doctor.StatusFail,
						Message: "b2",
					}, errors.New("boom")
				},
			},
			doctor.CheckSpec{
				ID:    "disabled.check",
				Group: doctor.GroupConfig,
				Enabled: func(context.Context) bool {
					return false
				},
				Run: func(context.Context) (doctor.Check, error) {
					disabledRan = true
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "net.ping",
				Group: doctor.GroupNetwork,
				Run: func(context.Context) (doctor.Check, error) {
					panic("unexpected panic")
				},
			},
			doctor.CheckSpec{
				ID:    "state.cache",
				Group: "Cache",
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "cache"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "auth.tok",
				Group: doctor.GroupAuth,
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusWarn, Message: "expiring"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "deps.git",
				Group: "Deps",
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "git"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "config.file",
				Group: doctor.GroupConfig,
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "loaded"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "install.path",
				Group: doctor.GroupInstall,
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK, Message: "clean"}, nil
				},
			},
		)

		got := runner.Run(t.Context(), doctor.RunOptions{})
		if disabledRan {
			t.Fatal("disabled check should not run")
		}

		wantIDs := []string{
			"install.path",
			"config.file",
			"deps.git",
			"auth.tok",
			"state.cache",
			"net.ping",
			"smoke.e2e",
			"beta.one",
			"beta.two",
			"alpha.one",
		}

		gotIDs := make([]string, len(got))
		for i, c := range got {
			gotIDs[i] = c.ID
		}

		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("order = %v, want %v", gotIDs, wantIDs)
		}

		// Error check becomes StatusFail with err.Error().
		if got[8].Status != doctor.StatusFail || got[8].Message != "boom" {
			t.Fatalf("error check = %+v, want fail boom", got[8])
		}

		// Panic check becomes StatusFail with panic value.
		if got[5].Status != doctor.StatusFail ||
			!strings.Contains(got[5].Message, "unexpected panic") {
			t.Fatalf("panic check = %+v, want fail containing panic", got[5])
		}
	})

	t.Run("cross-group needs, offline skipping, and cycles", func(t *testing.T) {
		t.Parallel()

		smokeRan := false
		apiRan := false
		configDepRan := false

		runner := doctor.NewRunner(
			// Registered before auth.tok and in an earlier canonical group (Config < Auth).
			doctor.CheckSpec{
				ID:    "config.remote",
				Group: doctor.GroupConfig,
				Needs: []string{"auth.tok"},
				Run: func(context.Context) (doctor.Check, error) {
					configDepRan = true
					return doctor.Check{Status: doctor.StatusOK, Message: "ok"}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "auth.tok",
				Group: doctor.GroupAuth,
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusWarn, Message: "warn allows"}, nil
				},
			},
			doctor.CheckSpec{
				ID:      "network.api",
				Group:   doctor.GroupNetwork,
				Network: true,
				Run: func(context.Context) (doctor.Check, error) {
					apiRan = true
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "smoke.query",
				Group: doctor.GroupSmoke,
				Needs: []string{"network.api"},
				Run: func(context.Context) (doctor.Check, error) {
					smokeRan = true
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "cycle.a",
				Group: "Custom",
				Needs: []string{"cycle.b"},
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "cycle.b",
				Group: "Custom",
				Needs: []string{"cycle.a"},
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
			doctor.CheckSpec{
				ID:    "cycle.dep",
				Group: "Custom",
				Needs: []string{"cycle.a"},
				Run: func(context.Context) (doctor.Check, error) {
					return doctor.Check{Status: doctor.StatusOK}, nil
				},
			},
		)

		got := runner.Run(t.Context(), doctor.RunOptions{Offline: true})
		if apiRan || smokeRan {
			t.Fatalf("offline and dependent checks must not run: api=%v smoke=%v", apiRan, smokeRan)
		}

		if !configDepRan {
			t.Fatal("warn prerequisite should allow dependent check to run")
		}

		byID := make(map[string]doctor.Check, len(got))
		for _, c := range got {
			byID[c.ID] = c
		}

		if byID["network.api"].Status != doctor.StatusSkip ||
			byID["network.api"].Message != "--offline" {
			t.Fatalf("network.api = %+v", byID["network.api"])
		}

		if byID["smoke.query"].Status != doctor.StatusSkip ||
			byID["smoke.query"].Needs != "network.api" ||
			byID["smoke.query"].Message != "needs network.api" {
			t.Fatalf("smoke.query = %+v", byID["smoke.query"])
		}

		if byID["cycle.a"].Status != doctor.StatusFail ||
			!strings.Contains(byID["cycle.a"].Message, "cycle") {
			t.Fatalf("cycle.a = %+v", byID["cycle.a"])
		}

		if byID["cycle.b"].Status != doctor.StatusFail ||
			!strings.Contains(byID["cycle.b"].Message, "cycle") {
			t.Fatalf("cycle.b = %+v", byID["cycle.b"])
		}

		if byID["cycle.dep"].Status != doctor.StatusSkip ||
			byID["cycle.dep"].Needs != "cycle.a" {
			t.Fatalf("cycle.dep = %+v", byID["cycle.dep"])
		}
	})
}

func TestDetectInstallAndMethodHeuristics(t *testing.T) {
	t.Parallel()

	info := doctor.DetectInstall()
	if info.Executable == "" {
		t.Fatal("DetectInstall returned empty Executable")
	}

	if info.Method != "dev" {
		t.Fatalf(
			"DetectInstall().Method = %q, want %q for go test binary %q",
			info.Method,
			"dev",
			info.Executable,
		)
	}

	cases := []struct {
		exe  string
		want string
	}{
		{"", ""},
		{"/opt/homebrew/bin/tool", "homebrew"},
		{"/home/linuxbrew/.linuxbrew/Cellar/tool/1.0/bin/tool", "homebrew"},
		{"/nix/store/abc-tool/bin/tool", "nix"},
		{"/snap/tool/current/bin/tool", "snap"},
		{"/var/lib/flatpak/exports/bin/tool", "flatpak"},
		{"/home/alice/.cargo/bin/tool", "cargo"},
		{"/home/alice/go/bin/tool", "go"},
		{"/home/alice/.local/share/uv/tools/tool/bin/tool", "uv"},
		{"/home/alice/.local/pipx/venvs/tool/bin/tool", "pipx"},
		{"/home/alice/.local/share/pnpm/tool", "pnpm"},
		{"/home/alice/.bun/bin/tool", "bun"},
		{"/usr/local/lib/node_modules/tool/bin/tool", "npm"},
		{`C:\Users\alice\scoop\shims\tool.exe`, "scoop"},
		{`C:\ProgramData\chocolatey\bin\tool.exe`, "chocolatey"},
		{"/tmp/go-build1234/b001/exe/tool", "dev"},
		{"/work/target/debug/tool", "dev"},
		{"/usr/local/bin/tool", "system"},
		{"/home/alice/.local/bin/tool", ""},
	}

	for _, tc := range cases {
		if got := doctor.DetectInstallMethod(tc.exe); got != tc.want {
			t.Errorf("DetectInstallMethod(%q) = %q, want %q", tc.exe, got, tc.want)
		}
	}
}

func TestCheckDirWritableReadOnly(t *testing.T) {
	t.Parallel()

	t.Run("writable directory returns ok and leaves zero files", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		c := doctor.CheckDirWritable("state.dir", doctor.GroupState, dir)

		if c.Status != doctor.StatusOK {
			t.Fatalf("status = %q, want ok (%+v)", c.Status, c)
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}

		if len(entries) != 0 {
			t.Fatalf("CheckDirWritable created files in %s: %v", dir, entries)
		}
	})

	t.Run(
		"missing directory with writable ancestor returns info",
		func(t *testing.T) {
			t.Parallel()

			parent := t.TempDir()
			target := filepath.Join(parent, "nested", "cache")
			c := doctor.CheckDirWritable("state.cache", doctor.GroupState, target)

			if c.Status != doctor.StatusInfo {
				t.Fatalf("status = %q, want info (%+v)", c.Status, c)
			}
		},
	)

	t.Run("file path instead of directory returns fail", func(t *testing.T) {
		t.Parallel()

		file := filepath.Join(t.TempDir(), "notadir")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		c := doctor.CheckDirWritable("state.dir", doctor.GroupState, file)
		if c.Status != doctor.StatusFail {
			t.Fatalf("status = %q, want fail (%+v)", c.Status, c)
		}
	})

	t.Run("non-writable directory returns fail", func(t *testing.T) {
		t.Parallel()

		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod read-only dir check requires non-root unix")
		}

		dir := filepath.Join(t.TempDir(), "readonly")
		if err := os.Mkdir(dir, 0o555); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}

		t.Cleanup(func() {
			_ = os.Chmod(dir, 0o755)
		})

		c := doctor.CheckDirWritable("state.dir", doctor.GroupState, dir)
		if c.Status != doctor.StatusFail {
			t.Fatalf("status = %q, want fail (%+v)", c.Status, c)
		}
	})
}

func TestCheckBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture uses POSIX sh")
	}

	binDir := t.TempDir()
	t.Setenv("PATH", binDir)

	// Missing binary returns fail.
	missing := doctor.CheckBinary(t.Context(), "deps.tool", doctor.GroupDependencies, "no-such-bin")
	if missing.Status != doctor.StatusFail {
		t.Fatalf("missing binary status = %q, want fail (%+v)", missing.Status, missing)
	}

	// Present binary with sanitized multi-line version output returns ok.
	okBin := filepath.Join(binDir, "mycli")
	if err := os.WriteFile(
		okBin,
		[]byte("#!/bin/sh\nprintf 'mycli 2.1.0\\033[31m\\nextra line\\n'\n"),
		0o755,
	); err != nil {
		t.Fatalf("write okBin: %v", err)
	}

	okCheck := doctor.CheckBinary(
		t.Context(),
		"deps.mycli",
		doctor.GroupDependencies,
		"mycli",
		"--version",
	)
	if okCheck.Status != doctor.StatusOK {
		t.Fatalf("okCheck = %+v", okCheck)
	}

	if !strings.Contains(okCheck.Message, `mycli 2.1.0\x1b[31m at `+okBin) {
		t.Fatalf("unexpected message: %q", okCheck.Message)
	}

	// Failing probe returns warn.
	failProbe := filepath.Join(binDir, "badprobe")
	if err := os.WriteFile(
		failProbe,
		[]byte("#!/bin/sh\necho bad >&2\nexit 1\n"),
		0o755,
	); err != nil {
		t.Fatalf("write failProbe: %v", err)
	}

	warnCheck := doctor.CheckBinary(
		t.Context(),
		"deps.badprobe",
		doctor.GroupDependencies,
		"badprobe",
		"--version",
	)
	if warnCheck.Status != doctor.StatusWarn {
		t.Fatalf("warnCheck = %+v, want warn", warnCheck)
	}

	// Slow probe honors bounded context deadline.
	slowBin := filepath.Join(binDir, "slowbin")
	if err := os.WriteFile(slowBin, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatalf("write slowBin: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	slowCheck := doctor.CheckBinary(ctx, "deps.slow", doctor.GroupDependencies, "slowbin", "--v")
	if slowCheck.Status != doctor.StatusWarn {
		t.Fatalf("slowCheck = %+v, want warn", slowCheck)
	}
}

func TestCheckSocketPassive(t *testing.T) {
	t.Parallel()

	// Missing socket returns warn.
	missingPath := filepath.Join(t.TempDir(), "missing.sock")
	if c := doctor.CheckSocket(
		t.Context(),
		"state.sock",
		doctor.GroupState,
		missingPath,
	); c.Status != doctor.StatusWarn {
		t.Fatalf("missing socket = %+v, want warn", c)
	}

	// Regular file returns fail.
	regFile := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(regFile, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if c := doctor.CheckSocket(
		t.Context(),
		"state.sock",
		doctor.GroupState,
		regFile,
	); c.Status != doctor.StatusFail {
		t.Fatalf("regular file = %+v, want fail", c)
	}

	// Listening socket returns ok and sends zero bytes.
	sockPath := filepath.Join(t.TempDir(), "daemon.sock")
	lc := net.ListenConfig{}

	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatalf("Listen unix: %v", err)
	}

	defer func() { _ = ln.Close() }()

	bytesReadCh := make(chan int, 1)

	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			bytesReadCh <- -1
			return
		}

		defer func() { _ = conn.Close() }()

		buf := make([]byte, 16)
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))

		n, _ := conn.Read(buf)
		bytesReadCh <- n
	}()

	okCheck := doctor.CheckSocket(t.Context(), "state.sock", doctor.GroupState, sockPath)
	if okCheck.Status != doctor.StatusOK {
		t.Fatalf("listening socket = %+v, want ok", okCheck)
	}

	if n := <-bytesReadCh; n != 0 {
		t.Fatalf("CheckSocket sent %d bytes, want 0 (passive)", n)
	}

	// Closed/stale socket returns fail and is NOT unlinked.
	_ = ln.Close()

	// Ensure a stale socket file remains on disk after closing the listener.
	if _, statErr := os.Stat(sockPath); errors.Is(statErr, os.ErrNotExist) {
		ln2, err2 := lc.Listen(t.Context(), "unix", sockPath)
		if err2 != nil {
			t.Fatalf("Listen unix 2: %v", err2)
		}

		if ul, ok := ln2.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}

		_ = ln2.Close()
	}

	staleCheck := doctor.CheckSocket(t.Context(), "state.sock", doctor.GroupState, sockPath)
	if staleCheck.Status != doctor.StatusFail {
		t.Fatalf("stale socket = %+v, want fail", staleCheck)
	}

	if _, statErr := os.Stat(sockPath); statErr != nil {
		t.Fatalf("CheckSocket must not unlink stale socket: %v", statErr)
	}
}
