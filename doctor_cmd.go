package naja

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/zigai/naja/doctor"
)

var (
	errDoctorYesRequiresFix = errors.New("--yes requires --fix")
	errDoctorCollectMissing = errors.New("doctor report collector is not configured")
)

// DoctorRunOptions holds parsed CLI flags passed to DoctorCommandConfig.Collect and Fixes.
//
//exhaustruct:optional
type DoctorRunOptions struct {
	JSON    bool
	Fix     bool
	Yes     bool
	Offline bool
	Quiet   bool
}

// DoctorCollectFunc gathers a diagnostic doctor.Report for the current run.
type DoctorCollectFunc func(
	ctx context.Context,
	cmd *cobra.Command,
	opts DoctorRunOptions,
) (doctor.Report, error)

// DoctorFixesFunc returns automated repair specs matching report checks.
type DoctorFixesFunc func(
	ctx context.Context,
	cmd *cobra.Command,
	report doctor.Report,
	opts DoctorRunOptions,
) ([]doctor.FixSpec, error)

// DoctorCommandConfig configures the standard Cobra `doctor` command created by NewDoctorCommand.
//
//exhaustruct:optional
type DoctorCommandConfig struct {
	Short             string
	Long              string
	AppName           string
	SupportFix        bool
	SupportOffline    bool
	RecollectAfterFix bool
	JSONFlag          *bool
	QuietFlag         *bool
	ExtraFlags        func(cmd *cobra.Command)
	RenderJSON        func(w io.Writer, report doctor.Report) error
	Collect           DoctorCollectFunc
	Fixes             DoctorFixesFunc
}

type doctorFlags struct {
	localJSON  bool
	localQuiet bool
	fix        bool
	yes        bool
	offline    bool
}

// NewDoctorCommand builds a standard top-level Cobra `doctor` command supporting read-only
// inspection, optional --fix / --yes / --offline / --quiet / --json flags, and exit code 1 on fail.
func NewDoctorCommand(cfg DoctorCommandConfig) *cobra.Command {
	short := cfg.Short
	if short == "" {
		short = "Diagnose installation, configuration, and environment"
	}

	var flags doctorFlags

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: short,
		Long:  cfg.Long,
		Args: func(c *cobra.Command, args []string) error {
			return validateDoctorArgs(c, args, cfg, &flags)
		},
		RunE: func(c *cobra.Command, _ []string) error {
			return runDoctorCommand(c, cfg, &flags)
		},
	}

	registerDoctorFlags(cmd, cfg, &flags)

	if cfg.ExtraFlags != nil {
		cfg.ExtraFlags(cmd)
	}

	return cmd
}

func validateDoctorArgs(
	cmd *cobra.Command,
	args []string,
	cfg DoctorCommandConfig,
	flags *doctorFlags,
) error {
	if len(args) > 0 {
		return NoArgs(cmd, args)
	}

	if cfg.SupportFix && flags.yes && !flags.fix {
		return &UsageError{Err: errDoctorYesRequiresFix}
	}

	return nil
}

func registerDoctorFlags(cmd *cobra.Command, cfg DoctorCommandConfig, flags *doctorFlags) {
	fs := cmd.Flags()
	if cfg.SupportFix {
		fs.BoolVar(&flags.fix, "fix", false, "Apply automatic repairs for detected problems")
		fs.BoolVarP(
			&flags.yes,
			"yes",
			"y",
			false,
			"Skip confirmation prompts for destructive repairs",
		)
	}

	if cfg.SupportOffline {
		fs.BoolVar(&flags.offline, "offline", false, "Skip checks that require network access")
	}

	if cfg.QuietFlag == nil {
		fs.BoolVarP(
			&flags.localQuiet,
			"quiet",
			"q",
			false,
			"Show only warnings, failures, skips, and summary",
		)
	}

	if cfg.JSONFlag == nil {
		fs.BoolVar(&flags.localJSON, "json", false, "Emit diagnostic report as JSON")
	}
}

func runDoctorCommand(cmd *cobra.Command, cfg DoctorCommandConfig, flags *doctorFlags) error {
	if cfg.Collect == nil {
		return errDoctorCollectMissing
	}

	opts := DoctorRunOptions{
		JSON:    resolveBoolFlag(cmd, "json", flags.localJSON, cfg.JSONFlag),
		Fix:     flags.fix,
		Yes:     flags.yes,
		Offline: flags.offline,
		Quiet:   resolveBoolFlag(cmd, "quiet", flags.localQuiet, cfg.QuietFlag),
	}

	report, err := cfg.Collect(cmd.Context(), cmd, opts)
	if err != nil {
		return err
	}

	if err := applyDoctorFixes(cmd, cfg, &report, opts); err != nil {
		return err
	}

	if err := renderDoctorOutput(cmd, cfg, report, opts); err != nil {
		return err
	}

	if code := doctor.ExitCode(report); code != ExitOK {
		return ExitErrorWithCode(code, nil)
	}

	return nil
}

func applyDoctorFixes(
	cmd *cobra.Command,
	cfg DoctorCommandConfig,
	report *doctor.Report,
	opts DoctorRunOptions,
) error {
	if !opts.Fix || cfg.Fixes == nil {
		return nil
	}

	specs, err := cfg.Fixes(cmd.Context(), cmd, *report, opts)
	if err != nil {
		return err
	}

	if err := doctor.RunFixes(cmd.Context(), report, specs, doctor.FixOptions{
		Stdin:  cmd.InOrStdin(),
		Stderr: cmd.ErrOrStderr(),
		Yes:    opts.Yes,
		Quiet:  opts.Quiet,
		JSON:   opts.JSON,
	}); err != nil {
		return fmt.Errorf("run doctor fixes: %w", err)
	}

	if cfg.RecollectAfterFix && len(report.Fixes) > 0 && cfg.Collect != nil {
		fixes := report.Fixes

		recollected, err := cfg.Collect(cmd.Context(), cmd, opts)
		if err != nil {
			return err
		}

		recollected.Fixes = fixes
		*report = recollected
	}

	return nil
}

func renderDoctorOutput(
	cmd *cobra.Command,
	cfg DoctorCommandConfig,
	report doctor.Report,
	opts DoctorRunOptions,
) error {
	appName := resolveDoctorAppName(cmd, cfg, report)

	if opts.JSON {
		if cfg.RenderJSON != nil {
			if err := cfg.RenderJSON(cmd.OutOrStdout(), report); err != nil {
				return fmt.Errorf("render doctor json: %w", err)
			}

			return nil
		}

		if err := doctor.RenderJSON(cmd.OutOrStdout(), report); err != nil {
			return fmt.Errorf("render doctor json: %w", err)
		}

		return nil
	}

	if err := doctor.RenderText(cmd.OutOrStdout(), report, doctor.RenderOptions{
		AppName: appName,
		Quiet:   opts.Quiet,
	}); err != nil {
		return fmt.Errorf("render doctor text: %w", err)
	}

	if !opts.Fix {
		_ = doctor.WriteFixHint(cmd.ErrOrStderr(), report, appName)
	}

	return nil
}

func resolveDoctorAppName(
	cmd *cobra.Command,
	cfg DoctorCommandConfig,
	report doctor.Report,
) string {
	if cfg.AppName != "" {
		return cfg.AppName
	}

	if report.Name != "" {
		return report.Name
	}

	if cmd.Root() != nil {
		return cmd.Root().DisplayName()
	}

	return ""
}

func resolveBoolFlag(cmd *cobra.Command, name string, localVal bool, shared *bool) bool {
	if shared != nil && *shared {
		return true
	}

	if localVal {
		return true
	}

	if root := cmd.Root(); root != nil {
		return flagBoolTrue(root, name)
	}

	return false
}
