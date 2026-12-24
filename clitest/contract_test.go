package clitest_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/clitest"
	"github.com/zigai/naja/doctor"
	"github.com/zigai/naja/term"
)

type spyTB struct {
	testing.TB

	mu     sync.Mutex
	errors []string
	failed bool
}

func newSpyTB(tb testing.TB) *spyTB {
	tb.Helper()

	return &spyTB{
		TB: tb,
	}
}

func (s *spyTB) Helper() {}

func (s *spyTB) Context() context.Context {
	return s.TB.Context()
}

func (s *spyTB) Failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.failed
}

func (s *spyTB) Error(args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failed = true
	s.errors = append(s.errors, fmt.Sprint(args...))
}

func (s *spyTB) Errorf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failed = true
	s.errors = append(s.errors, fmt.Sprintf(format, args...))
}

func (s *spyTB) containsError(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, msg := range s.errors {
		if strings.Contains(msg, substr) {
			return true
		}
	}

	return false
}

func (s *spyTB) allErrors() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return strings.Join(s.errors, "\n")
}

func TestRunAndRunWithStdin(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{
			Use:   "echoapp",
			Short: "Echo standard input",
			Args:  naja.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				buf := make([]byte, 64)
				n, _ := cmd.InOrStdin().Read(buf)
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "out:%s", string(buf[:n]))
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), "err:ok")

				return nil
			},
		}
		naja.Apply(root)

		return root
	}

	res := clitest.RunWithStdin(t.Context(), newRoot(), "hello")
	if res.ExitCode != naja.ExitOK || res.Stdout != "out:hello" || res.Stderr != "err:ok" {
		t.Fatalf("unexpected RunWithStdin result: %+v", res)
	}

	emptyRes := clitest.Run(t.Context(), newRoot())
	if emptyRes.ExitCode != naja.ExitOK || emptyRes.Stdout != "out:" {
		t.Fatalf("unexpected Run result with nil args: %+v", emptyRes)
	}
}

func TestAssertContractConformingSmallCLI(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		var (
			jsonOut bool
			quiet   bool
			mode    string
			format  string
			port    int
			timeout time.Duration
			since   time.Duration
			input   string
			outDir  string
			host    string
		)

		root := &cobra.Command{
			Use:   "demo",
			Short: "Manage demo resources",
		}
		root.PersistentFlags().BoolVar(&jsonOut, "json", false, "Emit JSON output")
		root.PersistentFlags().BoolVarP(&quiet, "quiet", "q", false, "Suppress non-error output")
		naja.BindVersion(root, term.VersionInfo{Version: "1.2.3"})

		runCmd := &cobra.Command{
			Use:   "run <file>",
			Short: "Run a workflow file",
			Args: naja.ExactArgs(
				naja.Argument{Name: "<file>", Description: "Workflow file path"},
			),
			RunE: noopRunE,
		}
		naja.EnumFlag(
			runCmd,
			&mode,
			"mode",
			"m",
			"fast",
			[]string{"fast", "safe"},
			nil,
			"Execution mode",
		)
		naja.BoundedIntFlag(runCmd, &port, "port", "p", 0, 1, 65535, "Listen port")
		naja.PositiveDurationFlag(
			runCmd,
			&timeout,
			"timeout",
			"t",
			5*time.Second,
			"Request timeout",
		)
		naja.HumanDurationFlag(runCmd, &since, "since", "s", 0, "Lookback window")
		naja.PathFlag(runCmd, &input, "input", "i", "", "Input config path", "yaml")
		naja.DirFlag(runCmd, &outDir, "out-dir", "d", "", "Output directory")
		naja.SetFlagEnv(runCmd.Flags().Lookup("mode"), "DEMO_MODE")

		jobsGroup := &cobra.Command{
			Use:   "jobs",
			Short: "Inspect and control jobs",
		}
		naja.MarkGroup(jobsGroup)

		listCmd := &cobra.Command{
			Use:   "list",
			Short: "List active jobs",
			Args:  naja.NoArgs,
			RunE:  noopRunE,
		}
		naja.FormatFlag(listCmd, &format, "table", nil, "")

		connectCmd := &cobra.Command{
			Use:   "connect",
			Short: "Connect to a remote host",
			Args:  naja.NoArgs,
			RunE:  noopRunE,
		}
		connectCmd.Flags().StringVarP(&host, "host", "h", "", "Target hostname")

		jobsGroup.AddCommand(listCmd, connectCmd)

		docCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			AppName:        "demo",
			SupportFix:     true,
			SupportOffline: true,
			JSONFlag:       &jsonOut,
			QuietFlag:      &quiet,
			Collect: func(
				_ context.Context,
				_ *cobra.Command,
				_ naja.DoctorRunOptions,
			) (doctor.Report, error) {
				return doctor.Report{Name: "demo", Version: "1.2.3"}, nil
			},
		})

		root.AddCommand(runCmd, jobsGroup)
		naja.OrderBuiltins(root, docCmd)
		naja.Apply(root)

		return root
	}

	clitest.AssertContract(t, newRoot)
}

func TestAssertContractConformingGroupedTwentyPlusCLI(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{
			Use:   "bigcli",
			Short: "Large multi-command CLI",
		}
		root.PersistentFlags().Bool("json", false, "Emit JSON output")
		root.AddGroup(
			&cobra.Group{ID: "core", Title: "Core"},
			&cobra.Group{ID: "ops", Title: "Operations"},
		)
		naja.BindVersion(root, term.VersionInfo{Version: "2.0.0"})

		for i := range 20 {
			groupID := "core"
			if i >= 10 {
				groupID = "ops"
			}

			root.AddCommand(&cobra.Command{
				Use:     fmt.Sprintf("cmd%02d", i),
				Short:   fmt.Sprintf("Execute command %02d", i),
				GroupID: groupID,
				Args:    naja.NoArgs,
				RunE:    noopRunE,
			})
		}

		docCmd := naja.NewDoctorCommand(naja.DoctorCommandConfig{
			AppName: "bigcli",
			Collect: func(
				_ context.Context,
				_ *cobra.Command,
				_ naja.DoctorRunOptions,
			) (doctor.Report, error) {
				return doctor.Report{Name: "bigcli", Version: "2.0.0"}, nil
			},
		})

		naja.OrderBuiltins(root, docCmd)
		naja.Apply(root)

		return root
	}

	clitest.AssertContract(t, newRoot)
}

func TestAssertContractOptionsSkipVersionAndCompletions(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{
			Use:     "plain",
			Short:   "Single command without BindVersion",
			Version: "0.1.0",
			RunE:    noopRunE,
		}
		root.CompletionOptions.DisableDefaultCmd = true
		naja.Apply(root)

		return root
	}

	clitest.AssertContract(
		t,
		newRoot,
		clitest.WithSkipVersion(),
		clitest.WithSkipCompletions(),
	)
}

func TestAssertContractDisableDefaultCompletionWithSetHelpCommand(t *testing.T) {
	t.Parallel()

	t.Run("with_order_builtins", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{
				Use:   "app",
				Short: "Manage resources",
			}
			root.CompletionOptions.DisableDefaultCmd = true
			root.SetHelpCommand(&cobra.Command{
				Use:   "help [command]",
				Short: "Show help for any command",
				Run: func(c *cobra.Command, args []string) {
					target, _, err := c.Root().Find(args)
					if err != nil || target == nil {
						_ = c.Root().Usage()
						return
					}

					_ = target.Help()
				},
			})
			root.AddCommand(&cobra.Command{
				Use:   "ping",
				Short: "Ping service",
				Args:  naja.NoArgs,
				RunE:  noopRunE,
			})
			naja.OrderBuiltins(root, nil)
			naja.Apply(root)

			return root
		}

		clitest.AssertContract(t, newRoot, clitest.WithSkipVersion())
	})

	t.Run("without_order_builtins_when_help_configured", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{
				Use:   "app",
				Short: "Manage resources",
			}
			root.CompletionOptions.DisableDefaultCmd = true

			customHelp := &cobra.Command{
				Use:   "help [command]",
				Short: "Show help for any command",
				Run: func(c *cobra.Command, args []string) {
					target, _, err := c.Root().Find(args)
					if err != nil || target == nil {
						_ = c.Root().Usage()
						return
					}

					_ = target.Help()
				},
			}
			naja.Apply(customHelp)
			root.SetHelpCommand(customHelp)

			root.AddCommand(&cobra.Command{
				Use:   "ping",
				Short: "Ping service",
				Args:  naja.NoArgs,
				RunE:  noopRunE,
			})
			naja.Apply(root)

			return root
		}

		clitest.AssertContract(t, newRoot, clitest.WithSkipVersion())
	})
}

func TestAssertContractNewInvariantsAndOptions(t *testing.T) {
	t.Parallel()

	t.Run("missing version fails without WithSkipVersion", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
			naja.Apply(root)

			return root
		}

		ft := newSpyTB(t)
		clitest.AssertContract(ft, newRoot)

		if !ft.containsError("missing -V, --version") {
			t.Fatalf("expected missing version failure, got:\n%s", ft.allErrors())
		}
	})

	t.Run("WithAllowCommandGroups permits structural groups under 20", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{Use: "app", Short: "Demo"}
			root.AddGroup(
				&cobra.Group{ID: "harnesses", Title: "Harnesses"},
				&cobra.Group{ID: "commands", Title: "Commands"},
			)
			root.AddCommand(
				&cobra.Command{
					Use:     "claude",
					GroupID: "harnesses",
					Short:   "Run Claude",
					Args:    naja.NoArgs,
					RunE:    noopRunE,
				},
				&cobra.Command{
					Use:     "list",
					GroupID: "commands",
					Short:   "List sessions",
					Args:    naja.NoArgs,
					RunE:    noopRunE,
				},
			)
			naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
			naja.OrderBuiltins(root, nil)
			naja.Apply(root)

			return root
		}

		clitest.AssertContract(t, newRoot, clitest.WithAllowCommandGroups())
	})

	t.Run("scoped logs short flags coexist with sibling commands", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{Use: "app", Short: "Demo"}
			applyCmd := &cobra.Command{
				Use:   "apply",
				Short: "Apply plan",
				Args:  naja.NoArgs,
				RunE:  noopRunE,
			}
			applyCmd.Flags().BoolP("dry-run", "n", false, "Preview without writing")

			listCmd := &cobra.Command{
				Use:   "list",
				Short: "List items",
				Args:  naja.NoArgs,
				RunE:  noopRunE,
			}
			listCmd.Flags().IntP("limit", "l", 20, "Maximum results")

			logsCmd := &cobra.Command{
				Use:   "logs",
				Short: "Display diagnostic logs",
				Args:  naja.NoArgs,
				RunE:  noopRunE,
			}
			logsCmd.Flags().IntP("lines", "n", 50, "Recent lines")
			logsCmd.Flags().StringP("level", "l", "", "Minimum level")

			root.AddCommand(applyCmd, listCmd, logsCmd)
			naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
			naja.OrderBuiltins(root, nil)
			naja.Apply(root)

			return root
		}

		clitest.AssertContract(t, newRoot)
	})

	t.Run("custom flag groups on single-command utility pass", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{Use: "viewer", Short: "View images", RunE: noopRunE}
			root.Flags().Bool("zoom", false, "Fit image to window")
			naja.SetFlagGroup(root.Flags().Lookup("zoom"), "Viewer")
			root.Flags().Int("cols", 4, "Grid columns")
			naja.SetFlagGroup(root.Flags().Lookup("cols"), "Gallery")
			naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
			naja.Apply(root)

			return root
		}

		clitest.AssertContract(t, newRoot)
	})

	t.Run("detects forbidden boolean negation, --plain, and secret flag", func(t *testing.T) {
		t.Parallel()

		newRoot := func() *cobra.Command {
			root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
			root.Flags().Bool("no-json", false, "Disable JSON")
			root.Flags().Bool("plain", false, "Emit plain output")
			root.Flags().String("token", "", "API token")
			naja.BindVersion(root, term.VersionInfo{Version: "1.0.0"})
			naja.Apply(root)

			return root
		}

		ft := newSpyTB(t)
		clitest.AssertContract(ft, newRoot)

		for _, want := range []string{
			"forbidden boolean negation --no-json",
			"--plain",
			"secret via CLI flag --token",
		} {
			if !ft.containsError(want) {
				t.Errorf("expected failure containing %q, got:\n%s", want, ft.allErrors())
			}
		}
	})
}

func TestAssertContractOmittingOrderBuiltinsReportsHelpPositionNotMismatch(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{
			Use:   "app",
			Short: "Manage resources",
		}
		root.AddCommand(&cobra.Command{
			Use:   "ping",
			Short: "Ping service",
			Args:  naja.NoArgs,
			RunE:  noopRunE,
		})
		naja.Apply(root)

		return root
	}

	spy := newSpyTB(t)
	clitest.AssertContract(spy, newRoot)

	if !spy.Failed() {
		t.Fatal("expected AssertContract to fail when OrderBuiltins is omitted")
	}

	if !spy.containsError("help subcommand on \"app\" is at index 1, want last (2)") {
		t.Fatalf("expected help-not-last error, got:\n%s", spy.allErrors())
	}

	if spy.containsError("rendered --help order") {
		t.Fatalf("unexpected spurious rendered --help order mismatch:\n%s", spy.allErrors())
	}
}

func TestAssertContractDetectsViolations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		buildRoot func() *cobra.Command
		wantErr   string
	}{
		{
			name: "rule_1_h_bound_to_help",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.InitDefaultHelpFlag()
				root.SilenceErrors = true
				root.SilenceUsage = true
				root.SetHelpFunc(func(c *cobra.Command, _ []string) {
					_, _ = fmt.Fprintln(
						c.OutOrStdout(),
						"Usage:\n  app\n\nFlags:\n  -h, --help   Show help",
					)
				})

				return root
			},
			wantErr: "binds -h to --help",
		},
		{
			name: "rule_1_unbound_h_returns_zero",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				naja.Apply(root)
				root.SetFlagErrorFunc(func(_ *cobra.Command, _ error) error {
					return nil
				})

				return root
			},
			wantErr: "-h exit = 0, want 2",
		},
		{
			name: "rule_2_help_not_last_in_flags",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().Bool("alpha", false, "Alpha option")
				naja.Apply(root)
				root.SetHelpFunc(func(c *cobra.Command, _ []string) {
					_, _ = fmt.Fprintln(
						c.OutOrStdout(),
						"Usage:\n  app [flags]\n\nFlags:\n      --help    Show help\n      --alpha   Alpha option",
					)
				})

				return root
			},
			wantErr: "--help is not last in Flags:",
		},
		{
			name: "rule_3_version_shorthand_lowercase_v",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{
					Use:     "app",
					Short:   "Demo",
					Version: "1.0.0",
					RunE:    noopRunE,
				}
				root.Flags().BoolP("version", "v", false, "Print version")
				naja.Apply(root)

				return root
			},
			wantErr: `shorthand = "v", want "V"`,
		},
		{
			name: "rule_4_short_flag_collision_across_commands",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				cmdA := &cobra.Command{Use: "alpha", Short: "Alpha", RunE: noopRunE}
				cmdA.Flags().StringP("target", "t", "", "Target")

				cmdB := &cobra.Command{Use: "beta", Short: "Beta", RunE: noopRunE}
				cmdB.Flags().StringP("tag", "t", "", "Tag")
				root.AddCommand(cmdA, cmdB)
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				return root
			},
			wantErr: "short flag -t maps to both --target",
		},
		{
			name: "rule_4_long_flag_shorthand_drift",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				cmdA := &cobra.Command{Use: "alpha", Short: "Alpha", RunE: noopRunE}
				cmdA.Flags().BoolP("quiet", "q", false, "Quiet output")

				cmdB := &cobra.Command{Use: "beta", Short: "Beta", RunE: noopRunE}
				cmdB.Flags().Bool("quiet", false, "Quiet output")
				root.AddCommand(cmdA, cmdB)
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				return root
			},
			wantErr: "flag --quiet has inconsistent shorthand",
		},
		{
			name: "rule_4_reserved_long_only_has_shorthand",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().BoolP("no-cache", "C", false, "Disable cache")
				naja.Apply(root)

				return root
			},
			wantErr: "flag --no-cache on \"app\" must remain long-only",
		},
		{
			name: "rule_5_colon_in_subcommand_name",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.AddCommand(&cobra.Command{
					Use:   "db:migrate",
					Short: "Migrate DB",
					RunE:  noopRunE,
				})
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				return root
			},
			wantErr: "contains forbidden ':' in subcommand name",
		},
		{
			name: "rule_5_doctor_not_second_to_last",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				doc := &cobra.Command{Use: "doctor", Short: "Diagnose", RunE: noopRunE}
				other := &cobra.Command{Use: "run", Short: "Run work", RunE: noopRunE}
				root.AddCommand(doc, other)
				root.InitDefaultHelpCmd()
				naja.Apply(root)

				return root
			},
			wantErr: "doctor subcommand on \"app\" is at index",
		},
		{
			name: "rule_5_help_not_last_subcommand",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.AddCommand(&cobra.Command{Use: "run", Short: "Run work", RunE: noopRunE})
				root.InitDefaultHelpCmd()
				root.InitDefaultCompletionCmd()
				naja.Apply(root)

				return root
			},
			wantErr: "help subcommand on \"app\" is at index",
		},
		{
			name: "rule_6_groups_under_20_commands",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.AddGroup(&cobra.Group{ID: "core", Title: "Core"})
				root.AddCommand(&cobra.Command{
					Use:     "run",
					Short:   "Run work",
					GroupID: "core",
					RunE:    noopRunE,
				})
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				return root
			},
			wantErr: "defines 1 Groups()",
		},
		{
			name: "rule_6_multiword_group_heading_and_additional_commands",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.AddGroup(&cobra.Group{ID: "git", Title: "Git & GitHub"})

				for i := range 20 {
					root.AddCommand(&cobra.Command{
						Use:     fmt.Sprintf("cmd%02d", i),
						Short:   "Run",
						GroupID: "git",
						RunE:    noopRunE,
					})
				}

				root.AddCommand(&cobra.Command{
					Use:   "stray",
					Short: "Stray command",
					RunE:  noopRunE,
				})
				naja.Apply(root)

				return root
			},
			wantErr: "must be a single word",
		},
		{
			name: "rule_7_lowercase_command_and_flag_descriptions",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "lowercase root", RunE: noopRunE}
				root.Flags().String("name", "", "lowercase flag")
				naja.Apply(root)

				return root
			},
			wantErr: "must start with an uppercase letter",
		},
		{
			name: "rule_8_stutter_metavar",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().String("status", "", "Filter status")
				naja.SetMetavar(root.Flags().Lookup("status"), "<status>")
				naja.Apply(root)

				return root
			},
			wantErr: "repeats flag name in metavar <status>",
		},
		{
			name: "rule_8_leaked_temp_dir_default",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().String("sock", filepath.Join(os.TempDir(), "app.sock"), "Socket path")
				naja.Apply(root)

				return root
			},
			wantErr: "leaks host path",
		},
		{
			name: "rule_8_leaked_home_dir_default",
			buildRoot: func() *cobra.Command {
				home, err := os.UserHomeDir()
				if err != nil || len(home) <= 1 {
					home = os.TempDir()
				}

				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.Flags().String("cfg", filepath.Join(home, "app.toml"), "Config path")
				naja.Apply(root)

				return root
			},
			wantErr: "leaks host path",
		},
		{
			name: "rule_8_bool_noise_in_rendered_help",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				naja.Apply(root)
				root.SetHelpFunc(func(c *cobra.Command, _ []string) {
					_, _ = fmt.Fprintln(
						c.OutOrStdout(),
						"Usage:\n  app [flags]\n\nFlags:\n"+
							"      --verbose   Verbose [=true|false]\n"+
							"      --help      Show help",
					)
				})

				return root
			},
			wantErr: `contains forbidden "[=true|false]"`,
		},
		{
			name: "rule_9_bare_group_exits_zero_instead_of_2",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				grp := &cobra.Command{Use: "jobs", Short: "Manage jobs"}
				grp.AddCommand(&cobra.Command{Use: "list", Short: "List jobs", RunE: noopRunE})
				root.AddCommand(grp)
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				grp.RunE = func(c *cobra.Command, _ []string) error {
					return c.Help()
				}

				return root
			},
			wantErr: "bare group \"app jobs\" exit = 0, want 2",
		},
		{
			name: "rule_10_json_error_invalid_payload",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
				root.PersistentFlags().Bool("json", false, "Emit JSON")
				naja.Apply(root)
				root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
					return &naja.UsageError{Code: "wrong_code", Err: err}
				})

				return root
			},
			wantErr: `error.code = "wrong_code", want "invalid_argument"`,
		},
		{
			name: "rule_10_bare_group_json_wrong_code",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.PersistentFlags().Bool("json", false, "Emit JSON")

				grp := &cobra.Command{Use: "jobs", Short: "Manage jobs"}
				grp.AddCommand(&cobra.Command{Use: "list", Short: "List jobs", RunE: noopRunE})
				root.AddCommand(grp)
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				grp.RunE = func(_ *cobra.Command, _ []string) error {
					return &naja.UsageError{
						Code: "custom_code",
						Err:  errors.New("subcommand missing"),
					}
				}

				return root
			},
			wantErr: `want "missing_subcommand"`,
		},
		{
			name: "rule_11_complete_runs_command_handler",
			buildRoot: func() *cobra.Command {
				root := &cobra.Command{Use: "app", Short: "Demo"}
				root.AddCommand(&cobra.Command{
					Use:    cobra.ShellCompRequestCmd,
					Hidden: false,
					Short:  "Shadow complete command",
					RunE:   noopRunE,
				})
				naja.OrderBuiltins(root, nil)
				naja.Apply(root)

				return root
			},
			wantErr: "executed Run/RunE handler",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			spy := newSpyTB(t)
			clitest.AssertContract(spy, tc.buildRoot)

			if !spy.Failed() {
				t.Fatalf("expected AssertContract to fail with %q, but it passed", tc.wantErr)
			}

			if !spy.containsError(tc.wantErr) {
				t.Fatalf(
					"expected error containing %q, got:\n%s",
					tc.wantErr,
					spy.allErrors(),
				)
			}
		})
	}
}

func TestAssertContractDetectsGlobalEnableCommandSorting(t *testing.T) {
	orig := cobra.EnableCommandSorting
	cobra.EnableCommandSorting = true

	t.Cleanup(func() {
		cobra.EnableCommandSorting = orig
	})

	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo"}
		root.AddCommand(
			&cobra.Command{Use: "zebra", Short: "Zebra", RunE: noopRunE},
			&cobra.Command{Use: "alpha", Short: "Alpha", RunE: noopRunE},
		)
		root.InitDefaultCompletionCmd()
		root.InitDefaultHelpCmd()

		// Bypass naja.Apply's ConfigureSorting by re-enabling after Apply.
		naja.Apply(root)

		cobra.EnableCommandSorting = true

		return root
	}

	spy := newSpyTB(t)
	clitest.AssertContract(spy, newRoot)

	if !spy.containsError("cobra.EnableCommandSorting must be false") {
		t.Fatalf("expected EnableCommandSorting error, got:\n%s", spy.allErrors())
	}
}

func TestAssertContractRejectsAdditionalCommandsInTwentyPlus(t *testing.T) {
	t.Parallel()

	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo"}
		root.AddGroup(&cobra.Group{ID: "core", Title: "Core"})

		for i := range 20 {
			root.AddCommand(&cobra.Command{
				Use:     fmt.Sprintf("cmd%02d", i),
				Short:   "Run",
				GroupID: "core",
				RunE:    noopRunE,
			})
		}

		root.AddCommand(&cobra.Command{
			Use:   "unassigned",
			Short: "Unassigned command",
			RunE:  noopRunE,
		})
		naja.Apply(root)

		return root
	}

	spy := newSpyTB(t)
	clitest.AssertContract(spy, newRoot)

	if !spy.containsError("Additional Commands:") || !spy.containsError("invalid GroupID") {
		t.Fatalf("expected unassigned / Additional Commands error, got:\n%s", spy.allErrors())
	}
}

func TestAssertContractDetectsFormatJSONErrorEnvelope(t *testing.T) {
	t.Parallel()

	var format string

	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
		naja.FormatFlag(root, &format, "table", nil, "")
		naja.Apply(root)

		return root
	}

	clitest.AssertContract(t, newRoot, clitest.WithSkipVersion())

	newBrokenRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "app", Short: "Demo", RunE: noopRunE}
		naja.FormatFlag(root, &format, "table", nil, "")
		naja.Apply(root)
		root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
			return &naja.UsageError{Code: "bad_code", Err: err}
		})

		return root
	}

	spy := newSpyTB(t)
	clitest.AssertContract(spy, newBrokenRoot, clitest.WithSkipVersion())

	if !spy.containsError("--format json") || !spy.containsError(`want "invalid_argument"`) {
		t.Fatalf("expected --format json error envelope failure, got:\n%s", spy.allErrors())
	}
}

func noopRunE(_ *cobra.Command, _ []string) error {
	return nil
}
