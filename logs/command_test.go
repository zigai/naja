package logs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/logs"
	"github.com/zigai/naja/logview"
)

func TestLogsCommandGroupedHelpAndParseBoundaryValidation(t *testing.T) {
	t.Parallel()

	sourceResolved := false
	clearResolved := false

	buildRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		logsCmd := logs.NewCommand(logs.Config{
			HasComponents: true,
			AllowClear:    true,
			Now:           func() time.Time { return time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC) },
			ResolveSource: func(context.Context, *cobra.Command) (logview.Source, error) {
				sourceResolved = true
				return logview.FileSource{}, nil
			},
			ResolvePaths: func(context.Context, *cobra.Command) (logs.PathInfo, error) {
				return logs.PathInfo{Path: "/nonexistent/app.log"}, nil
			},
			ResolveClearFiles: func(context.Context, *cobra.Command, []string) ([]logview.FileSpec, error) {
				clearResolved = true
				return nil, nil
			},
		})
		root.AddCommand(logsCmd)
		naja.Apply(root, naja.WithWidth(110))

		return root
	}

	// Verify grouped help layout and free -h.
	var helpOut, helpErr bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		buildRoot(),
		strings.NewReader(""),
		&helpOut,
		&helpErr,
		naja.WithArgs([]string{"logs", "--help"}),
	)
	if code != naja.ExitOK {
		t.Fatalf("--help exit = %d, stderr = %q", code, helpErr.String())
	}

	helpText := helpOut.String()

	wantParts := []string{
		"\nFlags:\n",
		"\nFilter Flags:\n",
		"\nOutput Flags:\n",
		"path",
		"clear",
		"[choices: trace, debug, info, warn, error]",
	}
	for _, want := range wantParts {
		if !strings.Contains(helpText, want) {
			t.Errorf("help missing %q:\n%s", want, helpText)
		}
	}

	if strings.Contains(helpText, "[=true|false]") || strings.Contains(helpText, "-h, --help") {
		t.Fatalf("help contains forbidden boolean hint or -h:\n%s", helpText)
	}

	// Every invalid flag combination must exit 2 with empty stdout BEFORE resolving source/clear files.
	invalidCases := [][]string{
		{"logs", "-h"},
		{"logs", "--all", "--lines", "10"},
		{"logs", "--watch", "--until", "1h"},
		{"logs", "--watch", "--until", ""},
		{"logs", "--relative", "--utc"},
		{"logs", "--pretty"},
		{"logs", "--json", "--verbose"},
		{"logs", "--json", "--relative"},
		{"logs", "--json", "--no-wrap"},
		{"logs", "--ignore-case"},
		{"logs", "--invert-match"},
		{"logs", "--lines", "-1"},
		{"logs", "--lines", "100001"},
		{"logs", "--level", "bogus"},
		{"logs", "--level", ""},
		{"logs", "--since", ""},
		{"logs", "--since", "0s"},
		{"logs", "--since", "1h", "--until", "2h"},
		{"logs", "-c", ""},
		{"logs", "-c", "api,,db"},
		{"logs", "--field", "nope"},
		{"logs", "--grep", "["},
		{"logs", "--grep", ""},
		{"logs", "clear"},
		{"logs", "clear", "--json"},
	}

	for _, args := range invalidCases {
		sourceResolved = false
		clearResolved = false

		var stdout, stderr bytes.Buffer

		rc := naja.ExecuteWithIO(
			t.Context(),
			buildRoot(),
			strings.NewReader(""),
			&stdout,
			&stderr,
			naja.WithArgs(args),
		)
		if rc != naja.ExitUsage {
			t.Errorf("args %v exit = %d, want 2 (stderr=%q)", args, rc, stderr.String())
		}

		if stdout.Len() != 0 {
			t.Errorf("args %v wrote to stdout: %q", args, stdout.String())
		}

		if sourceResolved || clearResolved {
			t.Errorf("args %v triggered side-effect resolver before parse validation", args)
		}
	}
}

func TestLogsPathAndClearEndToEnd(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	backupPath := logPath + ".1"

	if err := os.WriteFile(
		logPath,
		[]byte(`{"time":"2026-12-10T12:00:00Z","level":"info","message":"hi"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write log: %v", err)
	}

	if err := os.WriteFile(backupPath, []byte("old\n"), 0o600); err != nil {
		t.Fatalf("write backup: %v", err)
	}

	buildRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo CLI"}
		root.AddCommand(logs.NewCommand(logs.Config{
			AllowClear: true,
			ResolveSource: func(context.Context, *cobra.Command) (logview.Source, error) {
				return logview.FileSource{Files: []logview.FileSpec{{Path: logPath}}}, nil
			},
			ResolvePaths: func(context.Context, *cobra.Command) (logs.PathInfo, error) {
				return logs.PathInfo{Path: logPath}, nil
			},
			ResolveClearFiles: func(context.Context, *cobra.Command, []string) ([]logview.FileSpec, error) {
				return []logview.FileSpec{{Path: logPath}}, nil
			},
		}))
		naja.Apply(root)

		return root
	}

	// path --json
	var pathOut, pathErr bytes.Buffer

	rc := naja.ExecuteWithIO(
		t.Context(),
		buildRoot(),
		strings.NewReader(""),
		&pathOut,
		&pathErr,
		naja.WithArgs([]string{"logs", "path", "--json"}),
	)
	if rc != naja.ExitOK {
		t.Fatalf("logs path --json rc=%d err=%q", rc, pathErr.String())
	}

	var pathDoc map[string]string
	if err := json.Unmarshal(pathOut.Bytes(), &pathDoc); err != nil || pathDoc["path"] != logPath {
		t.Fatalf("unexpected path JSON: %q (%v)", pathOut.String(), err)
	}

	// clear --yes --json
	var clearOut, clearErr bytes.Buffer

	rc = naja.ExecuteWithIO(
		t.Context(),
		buildRoot(),
		strings.NewReader(""),
		&clearOut,
		&clearErr,
		naja.WithArgs([]string{"logs", "clear", "--yes", "--json"}),
	)
	if rc != naja.ExitOK {
		t.Fatalf("logs clear --yes --json rc=%d err=%q", rc, clearErr.String())
	}

	var clearDoc map[string]any
	if err := json.Unmarshal(clearOut.Bytes(), &clearDoc); err != nil ||
		clearDoc["cleared"] != true || clearDoc["path"] != logPath {
		t.Fatalf("unexpected clear JSON: %q (%v)", clearOut.String(), err)
	}

	info, err := os.Stat(logPath)
	if err != nil || info.Size() != 0 {
		t.Fatalf("expected truncated log file, stat=(%v, %v)", info, err)
	}

	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("expected rotated backup removed, stat err = %v", err)
	}
}

func TestLogsInheritedJSONAndShortFlagOverrides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	logPath := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(
		logPath,
		[]byte(`{"time":"2026-12-10T12:00:00Z","level":"info","message":"hello"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write log: %v", err)
	}

	var globalJSON bool

	buildRoot := func() *cobra.Command {
		globalJSON = false
		root := &cobra.Command{Use: "agent", Short: "Agent CLI"}
		root.PersistentFlags().BoolVar(&globalJSON, "json", false, "Emit JSON")
		root.AddCommand(logs.NewCommand(logs.Config{
			JSONFlag: &globalJSON,
			ShortFlags: map[string]string{
				"lines": "l",
				"level": "",
				"watch": "",
				"all":   "",
				"since": "",
			},
			ResolveSource: func(context.Context, *cobra.Command) (logview.Source, error) {
				return logview.FileSource{Files: []logview.FileSpec{{Path: logPath}}}, nil
			},
			ResolvePaths: func(context.Context, *cobra.Command) (logs.PathInfo, error) {
				return logs.PathInfo{Path: logPath}, nil
			},
		}))
		naja.Apply(root)

		return root
	}

	// `agent --json logs -l 1` uses inherited --json and overridden -l for --lines.
	var out, errBuf bytes.Buffer

	rc := naja.ExecuteWithIO(
		t.Context(),
		buildRoot(),
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"--json", "logs", "-l", "1"}),
	)
	if rc != naja.ExitOK {
		t.Fatalf("agent --json logs -l 1 rc=%d err=%q", rc, errBuf.String())
	}

	var rec map[string]any
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil || rec["message"] != "hello" {
		t.Fatalf("expected JSON record from inherited --json, got %q (%v)", out.String(), err)
	}

	// Disabled shorthand `-w` must fail with exit 2.
	out.Reset()
	errBuf.Reset()

	rc = naja.ExecuteWithIO(
		t.Context(),
		buildRoot(),
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"logs", "-w"}),
	)
	if rc != naja.ExitUsage {
		t.Fatalf("disabled -w rc=%d, want 2 (err=%q)", rc, errBuf.String())
	}
}

func TestLogsUntilDateUsesEndOfDayBound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")

	content := strings.Join([]string{
		`{"time":"2026-12-09T23:59:59Z","level":"info","message":"prev-day"}`,
		`{"time":"2026-12-10T00:00:00Z","level":"info","message":"day-start"}`,
		`{"time":"2026-12-10T18:30:00Z","level":"info","message":"day-evening"}`,
		`{"time":"2026-12-10T23:59:59Z","level":"info","message":"day-end"}`,
		`{"time":"2026-12-11T00:00:00Z","level":"info","message":"next-day"}`,
	}, "\n") + "\n"

	if err := os.WriteFile(logPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}

	root := &cobra.Command{Use: "app", Short: "Demo CLI"}
	root.AddCommand(logs.NewCommand(logs.Config{
		Now: func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
		ResolveSource: func(context.Context, *cobra.Command) (logview.Source, error) {
			return logview.FileSource{Files: []logview.FileSpec{{Path: logPath}}}, nil
		},
	}))
	naja.Apply(root)

	var out, errBuf bytes.Buffer

	rc := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"logs", "--utc", "--since", "2026-12-10", "--until", "2026-12-10"}),
	)
	if rc != naja.ExitOK {
		t.Fatalf("logs --since/--until rc=%d err=%q", rc, errBuf.String())
	}

	got := out.String()
	for _, want := range []string{"day-start", "day-evening", "day-end"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected %q in output:\n%s", want, got)
		}
	}

	for _, unwanted := range []string{"prev-day", "next-day"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q in output:\n%s", unwanted, got)
		}
	}
}
