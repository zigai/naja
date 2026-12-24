package logs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/logview"
	"github.com/zigai/naja/term"
)

const (
	groupFlags                   = "Flags"
	groupFilterFlags             = "Filter Flags"
	groupOutputFlags             = "Output Flags"
	yieldShorthandsAnnotationKey = "naja.yield_persistent_shorthands"
	defaultTerminalCols          = 80
)

var (
	errAllAndLines        = errors.New("--all and --lines cannot be used together")
	errWatchAndUntil      = errors.New("--watch and --until cannot be used together")
	errRelativeAndUTC     = errors.New("--relative and --utc cannot be used together")
	errPrettyRequiresJSON = errors.New("--pretty requires --json")
	errJSONWithHumanFlags = errors.New(
		"--verbose, --relative, and --no-wrap cannot be used with --json",
	)
	errIgnoreCaseNeedsGrep = errors.New("--ignore-case requires --grep")
	errInvertNeedsGrep     = errors.New("--invert-match requires --grep")
	errInvalidLineCount    = errors.New("invalid line count: expected an integer from 0 to 100000")
	errSinceAfterUntil     = errors.New("invalid time filter: --since must not be after --until")
	errEmptyComponent      = errors.New("invalid component filter: component name cannot be empty")
	errEmptyGrep           = errors.New("invalid grep pattern: pattern cannot be empty")
	errClearNeedsYes       = errors.New(
		"clearing logs requires --yes in non-interactive or --json mode",
	)
	errNoSourceConfigured = errors.New("logs source resolver is not configured")
	errNoPathsConfigured  = errors.New("logs path resolver is not configured")
	errNoClearConfigured  = errors.New("logs clear resolver is not configured")
)

// PathInfo describes the resolved log location(s) printed by `logs path`.
//
//exhaustruct:optional
type PathInfo struct {
	Path        string
	Files       map[string]string
	Command     string
	JSONPayload any
}

// Config configures the standard `logs` Cobra command built by NewCommand.
//
// Set JSONFlag when the root command already owns a persistent --json bool variable so
// `app --json logs` and `app logs --json` share one flag without shadowing.
//
// Set ShortFlags to override or disable individual single-letter shorthands (map flag name ->
// shorthand, or "" to make a flag long-only, for example map[string]string{"lines": "l"}).
//
//exhaustruct:optional
type Config struct {
	Use                  string
	Short                string
	Long                 string
	HasComponents        bool
	KnownComponents      []string
	OmitComponentShort   bool
	OmitStructuredFields bool
	AllowPlainText       bool
	ComponentPrefixMatch bool
	OmitPath             bool
	AllowClear           bool
	JSONFlag             *bool
	ShortFlags           map[string]string
	HighSignalKeys       []string
	PruneKeys            []string
	PruneFunc            func(rec logview.Record, key string, val any) bool
	WriteJSON            func(w io.Writer, v any) error
	Now                  func() time.Time
	ResolveSource        func(ctx context.Context, cmd *cobra.Command) (logview.Source, error)
	ResolvePaths         func(ctx context.Context, cmd *cobra.Command) (PathInfo, error)
	ResolveClearFiles    func(ctx context.Context, cmd *cobra.Command, components []string) ([]logview.FileSpec, error)
}

type flagChangeChecker interface {
	Changed(name string) bool
}

type viewFlags struct {
	watch             bool
	lines             int
	all               bool
	level             string
	components        []string
	excludeComponents []string
	fields            []string
	since             string
	until             string
	grep              string
	ignoreCase        bool
	invertMatch       bool
	verbose           bool
	relative          bool
	utc               bool
	noWrap            bool
	json              bool
	pretty            bool
}

type clearFlags struct {
	yes        bool
	localJSON  bool
	components []string
}

// NewCommand constructs a Cobra `logs` command matching the CLI logs contract,
// complete with grouped flags, parse-boundary validation, `path`, and optional safe `clear`.
func NewCommand(cfg Config) *cobra.Command {
	use, short, long := resolveCommandMeta(cfg)

	var (
		vf         viewFlags
		parsedOpts logview.ViewOptions
	)

	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Annotations: map[string]string{
			yieldShorthandsAnnotationKey: "true",
		},
		Args: func(c *cobra.Command, args []string) error {
			opts, err := validateViewArgs(c, args, &vf, cfg)
			if err != nil {
				return err
			}

			parsedOpts = opts

			return nil
		},
		RunE: func(c *cobra.Command, _ []string) error {
			return runLogsView(c, cfg, parsedOpts)
		},
	}

	registerViewFlags(cmd, &vf, cfg)
	naja.SetFlagGroupOrder(cmd, groupFlags, groupFilterFlags, groupOutputFlags)

	if !cfg.OmitPath {
		cmd.AddCommand(newPathCommand(cfg))
	}

	if cfg.AllowClear {
		cmd.AddCommand(newClearCommand(cfg))
	}

	return cmd
}

func resolveCommandMeta(cfg Config) (string, string, string) {
	use := cfg.Use
	if use == "" {
		use = "logs"
	}

	short := cfg.Short
	if short == "" {
		short = "Display diagnostic logs"
	}

	long := cfg.Long
	if long == "" {
		long = short +
			".\n\nBy default, the 50 most recent records are shown in local time.\n" +
			"Use --json for JSON Lines output."
	}

	return use, short, long
}

func validateViewArgs(
	cmd *cobra.Command,
	args []string,
	vf *viewFlags,
	cfg Config,
) (logview.ViewOptions, error) {
	if len(args) > 0 {
		return logview.ViewOptions{}, fmt.Errorf("validate logs args: %w", naja.NoArgs(cmd, args))
	}

	opts, err := parseAndValidateViewFlags(cmd, vf, cfg)
	if err != nil {
		return logview.ViewOptions{}, &naja.UsageError{Err: err}
	}

	return opts, nil
}

func runLogsView(cmd *cobra.Command, cfg Config, opts logview.ViewOptions) error {
	if cfg.ResolveSource == nil {
		return errNoSourceConfigured
	}

	if !opts.Watch && !opts.All && opts.Lines == 0 {
		return nil
	}

	source, err := cfg.ResolveSource(cmd.Context(), cmd)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	opts.Warn = cmd.ErrOrStderr()
	opts.Render.Color = !opts.Render.JSON && term.ColorEnabled(out)
	opts.Render.TTY = term.IsTerminal(out)

	if opts.Render.TTY && opts.Render.Width <= 0 {
		opts.Render.Width = term.Width(out, defaultTerminalCols)
	}

	if err := source.Show(cmd.Context(), out, opts); err != nil {
		return fmt.Errorf("show logs: %w", err)
	}

	return nil
}

func shortFlag(cfg Config, name string, fallback string) string {
	if cfg.ShortFlags != nil {
		if override, ok := cfg.ShortFlags[name]; ok {
			return override
		}
	}

	if name == "component" && cfg.OmitComponentShort {
		return ""
	}

	return fallback
}

func resolveJSONEnabled(cmd *cobra.Command, localVal bool, shared *bool) bool {
	if shared != nil && *shared {
		return true
	}

	if localVal {
		return true
	}

	if root := cmd.Root(); root != nil {
		if root.PersistentFlags().Lookup("json") != nil {
			if val, err := root.PersistentFlags().GetBool("json"); err == nil && val {
				return true
			}
		}
	}

	return false
}

func registerViewFlags(cmd *cobra.Command, vf *viewFlags, cfg Config) {
	registerPrimaryFlags(cmd, vf, cfg)
	registerFilterFlags(cmd, vf, cfg)
	registerOutputFlags(cmd, vf, cfg)
}

func registerPrimaryFlags(cmd *cobra.Command, vf *viewFlags, cfg Config) {
	fs := cmd.Flags()

	fs.BoolVarP(
		&vf.watch,
		"watch",
		shortFlag(cfg, "watch", "w"),
		false,
		"Continue displaying new log records",
	)
	vf.lines = logview.DefaultLines
	linesFlag := fs.VarPF(
		&linesCountValue{target: &vf.lines},
		"lines",
		shortFlag(cfg, "lines", "n"),
		"Most recent lines to display (0 for none, max 100000)",
	)
	linesFlag.DefValue = strconv.Itoa(logview.DefaultLines)
	naja.SetMetavar(linesFlag, "<count>")
	fs.BoolVarP(
		&vf.all,
		"all",
		shortFlag(cfg, "all", "a"),
		false,
		"Display all historical log lines without limit",
	)

	for _, name := range []string{"watch", "lines", "all"} {
		naja.SetFlagGroup(fs.Lookup(name), groupFlags)
	}
}

func registerFilterFlags(cmd *cobra.Command, vf *viewFlags, cfg Config) {
	fs := cmd.Flags()

	fs.StringVarP(&vf.level, "level", shortFlag(cfg, "level", "l"), "", "Minimum log level")
	naja.SetMetavar(fs.Lookup("level"), "<choice>")
	naja.SetFlagChoices(cmd, "level", "trace", "debug", "info", "warn", "error")
	naja.SetFlagGroup(fs.Lookup("level"), groupFilterFlags)

	if cfg.HasComponents {
		fs.StringArrayVarP(
			&vf.components,
			"component",
			shortFlag(cfg, "component", "c"),
			nil,
			"Include only matching components (repeatable or comma-separated)",
		)
		naja.SetMetavar(fs.Lookup("component"), "<name...>")
		naja.SetFlagGroup(fs.Lookup("component"), groupFilterFlags)

		fs.StringArrayVar(
			&vf.excludeComponents,
			"exclude-component",
			nil,
			"Exclude matching components (repeatable or comma-separated)",
		)
		naja.SetMetavar(fs.Lookup("exclude-component"), "<name...>")
		naja.SetFlagGroup(fs.Lookup("exclude-component"), groupFilterFlags)

		if len(cfg.KnownComponents) > 0 {
			compCompletion := cobra.FixedCompletions(
				cfg.KnownComponents,
				cobra.ShellCompDirectiveNoFileComp,
			)
			_ = cmd.RegisterFlagCompletionFunc("component", compCompletion)
			_ = cmd.RegisterFlagCompletionFunc("exclude-component", compCompletion)
		}
	}

	if !cfg.OmitStructuredFields {
		fs.StringArrayVar(
			&vf.fields,
			"field",
			nil,
			"Match structured field (key=value or key!=value, repeatable)",
		)
		naja.SetMetavar(fs.Lookup("field"), "<key=value...>")
		naja.SetFlagGroup(fs.Lookup("field"), groupFilterFlags)
	}

	fs.StringVarP(
		&vf.since,
		"since",
		shortFlag(cfg, "since", "s"),
		"",
		"Records at or after a duration (15m, 2h, 1d, 1w), today, yesterday, or timestamp",
	)
	naja.SetMetavar(fs.Lookup("since"), "<time>")
	naja.SetFlagGroup(fs.Lookup("since"), groupFilterFlags)

	fs.StringVar(
		&vf.until,
		"until",
		"",
		"Records at or before a duration, today, yesterday, or timestamp",
	)
	naja.SetMetavar(fs.Lookup("until"), "<time>")
	naja.SetFlagGroup(fs.Lookup("until"), groupFilterFlags)

	fs.StringVarP(
		&vf.grep,
		"grep",
		shortFlag(cfg, "grep", "g"),
		"",
		"Match records against a regular expression",
	)
	naja.SetMetavar(fs.Lookup("grep"), "<regex>")
	naja.SetFlagGroup(fs.Lookup("grep"), groupFilterFlags)

	fs.BoolVarP(
		&vf.ignoreCase,
		"ignore-case",
		shortFlag(cfg, "ignore-case", "i"),
		false,
		"Ignore case when matching --grep",
	)
	naja.SetFlagGroup(fs.Lookup("ignore-case"), groupFilterFlags)

	fs.BoolVar(&vf.invertMatch, "invert-match", false, "Select records that do not match --grep")
	naja.SetFlagGroup(fs.Lookup("invert-match"), groupFilterFlags)
}

func registerOutputFlags(cmd *cobra.Command, vf *viewFlags, cfg Config) {
	fs := cmd.Flags()

	if !cfg.OmitStructuredFields {
		fs.BoolVarP(
			&vf.verbose,
			"verbose",
			shortFlag(cfg, "verbose", "v"),
			false,
			"Show all structured fields without compact pruning",
		)
		naja.SetFlagGroup(fs.Lookup("verbose"), groupOutputFlags)
	}

	fs.BoolVar(&vf.relative, "relative", false, "Show relative timestamps (e.g. 2m ago, just now)")
	fs.BoolVar(&vf.utc, "utc", false, "Use UTC instead of local time for display and time filters")
	fs.BoolVar(&vf.noWrap, "no-wrap", false, "Do not wrap long lines to terminal width")

	outputFlagNames := []string{"relative", "utc", "no-wrap"}

	if cfg.JSONFlag == nil {
		fs.BoolVar(&vf.json, "json", false, "Emit raw JSON Lines records")

		outputFlagNames = append(outputFlagNames, "json")
	}

	fs.BoolVar(&vf.pretty, "pretty", false, "Pretty-print --json output")

	outputFlagNames = append(outputFlagNames, "pretty")

	for _, name := range outputFlagNames {
		naja.SetFlagGroup(fs.Lookup(name), groupOutputFlags)
	}
}

func parseAndValidateViewFlags(
	cmd *cobra.Command,
	vf *viewFlags,
	cfg Config,
) (logview.ViewOptions, error) {
	fs := cmd.Flags()
	jsonActive := resolveJSONEnabled(cmd, vf.json, cfg.JSONFlag)

	if err := validateFlagCombinations(fs, vf, jsonActive); err != nil {
		return logview.ViewOptions{}, err
	}

	filter, loc, err := buildLogFilter(fs, vf, cfg)
	if err != nil {
		return logview.ViewOptions{}, err
	}

	return logview.ViewOptions{
		Lines:          vf.lines,
		All:            vf.all,
		Watch:          vf.watch,
		Filter:         filter,
		AllowPlainText: cfg.AllowPlainText,
		Render: logview.RenderOptions{
			Verbose:        vf.verbose,
			Relative:       vf.relative,
			UTC:            vf.utc,
			NoWrap:         vf.noWrap,
			JSON:           jsonActive,
			Pretty:         vf.pretty,
			Location:       loc,
			Now:            cfg.Now,
			HighSignalKeys: cfg.HighSignalKeys,
			PruneKeys:      cfg.PruneKeys,
			PruneFunc:      cfg.PruneFunc,
		},
	}, nil
}

func validateFlagCombinations(fs flagChangeChecker, vf *viewFlags, jsonActive bool) error {
	if err := validateModeConflicts(fs, vf); err != nil {
		return err
	}

	if err := validateJSONModeConflicts(vf, jsonActive); err != nil {
		return err
	}

	return validateFilterModeFlags(fs, vf)
}

func validateModeConflicts(fs flagChangeChecker, vf *viewFlags) error {
	if vf.all && fs.Changed("lines") {
		return errAllAndLines
	}

	if vf.watch && fs.Changed("until") {
		return errWatchAndUntil
	}

	if vf.relative && vf.utc {
		return errRelativeAndUTC
	}

	return nil
}

func validateJSONModeConflicts(vf *viewFlags, jsonActive bool) error {
	if vf.pretty && !jsonActive {
		return errPrettyRequiresJSON
	}

	if jsonActive && (vf.verbose || vf.relative || vf.noWrap) {
		return errJSONWithHumanFlags
	}

	return nil
}

func validateFilterModeFlags(fs flagChangeChecker, vf *viewFlags) error {
	grepChanged := fs.Changed("grep")
	if vf.ignoreCase && !grepChanged {
		return errIgnoreCaseNeedsGrep
	}

	if vf.invertMatch && !grepChanged {
		return errInvertNeedsGrep
	}

	if vf.lines < 0 || vf.lines > logview.MaxLines {
		return errInvalidLineCount
	}

	return nil
}

func buildLogFilter(
	fs flagChangeChecker,
	vf *viewFlags,
	cfg Config,
) (logview.Filter, *time.Location, error) {
	filter := logview.Filter{
		ComponentPrefixMatch: cfg.ComponentPrefixMatch,
		InvertMatch:          vf.invertMatch,
	}

	if fs.Changed("level") {
		lvl, err := logview.ParseLevel(vf.level)
		if err != nil {
			return logview.Filter{}, nil, fmt.Errorf("parse --level: %w", err)
		}

		filter.MinLevel = &lvl
	}

	if err := applyComponentFilters(fs, vf, cfg, &filter); err != nil {
		return logview.Filter{}, nil, err
	}

	if err := applyFieldFilters(vf, cfg, &filter); err != nil {
		return logview.Filter{}, nil, err
	}

	loc := time.Local //nolint:gosmopolitan // CLI logs default to workstation local time
	if vf.utc {
		loc = time.UTC
	}

	if err := applyTimeFilters(fs, vf, cfg, loc, &filter); err != nil {
		return logview.Filter{}, nil, err
	}

	if err := applyGrepFilter(fs, vf, &filter); err != nil {
		return logview.Filter{}, nil, err
	}

	return filter, loc, nil
}

func applyComponentFilters(
	fs flagChangeChecker,
	vf *viewFlags,
	cfg Config,
	filter *logview.Filter,
) error {
	if !cfg.HasComponents {
		return nil
	}

	if fs.Changed("component") {
		comps, err := splitComponents(vf.components)
		if err != nil {
			return err
		}

		filter.Components = comps
	}

	if fs.Changed("exclude-component") {
		excluded, err := splitComponents(vf.excludeComponents)
		if err != nil {
			return err
		}

		filter.ExcludeComponents = excluded
	}

	return nil
}

func applyFieldFilters(vf *viewFlags, cfg Config, filter *logview.Filter) error {
	if cfg.OmitStructuredFields {
		return nil
	}

	for _, expr := range vf.fields {
		ff, err := logview.ParseFieldFilter(expr)
		if err != nil {
			return fmt.Errorf("parse --field: %w", err)
		}

		filter.Fields = append(filter.Fields, ff)
	}

	return nil
}

func applyTimeFilters(
	fs flagChangeChecker,
	vf *viewFlags,
	cfg Config,
	loc *time.Location,
	filter *logview.Filter,
) error {
	now := time.Now()
	if cfg.Now != nil {
		now = cfg.Now()
	}

	if fs.Changed("since") {
		sinceTime, err := logview.ParseTimeBound(vf.since, now, loc, false)
		if err != nil {
			return fmt.Errorf("parse --since: %w", err)
		}

		filter.Since = &sinceTime
	}

	if fs.Changed("until") {
		untilTime, err := logview.ParseTimeBound(vf.until, now, loc, true)
		if err != nil {
			return fmt.Errorf("parse --until: %w", err)
		}

		filter.Until = &untilTime
	}

	if filter.Since != nil && filter.Until != nil && filter.Since.After(*filter.Until) {
		return errSinceAfterUntil
	}

	return nil
}

func applyGrepFilter(fs flagChangeChecker, vf *viewFlags, filter *logview.Filter) error {
	if !fs.Changed("grep") {
		return nil
	}

	if vf.grep == "" {
		return errEmptyGrep
	}

	pattern := vf.grep
	if vf.ignoreCase {
		pattern = "(?i)" + pattern
	}

	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return fmt.Errorf("invalid grep pattern: %w", err)
	}

	filter.Grep = compiled

	return nil
}

func splitComponents(raw []string) ([]string, error) {
	var out []string

	for _, entry := range raw {
		for part := range strings.SplitSeq(entry, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				return nil, errEmptyComponent
			}

			out = append(out, trimmed)
		}
	}

	if len(out) == 0 {
		return nil, errEmptyComponent
	}

	return out, nil
}

func newPathCommand(cfg Config) *cobra.Command {
	var localJSON bool

	cmd := &cobra.Command{
		Use:   "path",
		Short: "Print the diagnostic log file path",
		Args:  naja.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runPathCommand(c, cfg, localJSON)
		},
	}

	if cfg.JSONFlag == nil {
		cmd.Flags().BoolVar(&localJSON, "json", false, "Emit path information as JSON")
	}

	return cmd
}

func runPathCommand(cmd *cobra.Command, cfg Config, localJSON bool) error {
	if cfg.ResolvePaths == nil {
		return errNoPathsConfigured
	}

	info, err := cfg.ResolvePaths(cmd.Context(), cmd)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if resolveJSONEnabled(cmd, localJSON, cfg.JSONFlag) {
		return writePathJSON(out, info, cfg.WriteJSON)
	}

	return writePathText(out, info)
}

func writePathJSON(out io.Writer, info PathInfo, custom func(io.Writer, any) error) error {
	var payload any

	switch {
	case info.JSONPayload != nil:
		payload = info.JSONPayload
	case len(info.Files) > 0:
		payload = info.Files
	case info.Command != "":
		payload = map[string]string{"command": info.Command}
	default:
		payload = map[string]string{"path": info.Path}
	}

	writer := term.WriteJSON
	if custom != nil {
		writer = custom
	}

	if err := writer(out, payload); err != nil {
		return fmt.Errorf("write log path json: %w", err)
	}

	return nil
}

func writePathText(out io.Writer, info PathInfo) error {
	if len(info.Files) > 0 {
		keys := make([]string, 0, len(info.Files))
		for k := range info.Files {
			keys = append(keys, k)
		}

		slices.Sort(keys)

		for _, k := range keys {
			if _, err := fmt.Fprintf(out, "%s: %s\n", k, info.Files[k]); err != nil {
				return fmt.Errorf("write log path: %w", err)
			}
		}

		return nil
	}

	target := info.Path
	if target == "" {
		target = info.Command
	}

	if _, err := fmt.Fprintln(out, target); err != nil {
		return fmt.Errorf("write log path: %w", err)
	}

	return nil
}

func newClearCommand(cfg Config) *cobra.Command {
	var cf clearFlags

	cmd := &cobra.Command{
		Use:   "clear",
		Short: "Truncate the active log file and remove rotated backups",
		Annotations: map[string]string{
			yieldShorthandsAnnotationKey: "true",
		},
		Args: func(c *cobra.Command, args []string) error {
			return validateClearArgs(c, args, cfg, &cf)
		},
		RunE: func(c *cobra.Command, _ []string) error {
			return runClearCommand(c, cfg, &cf)
		},
	}

	registerClearFlags(cmd, cfg, &cf)

	return cmd
}

func registerClearFlags(cmd *cobra.Command, cfg Config, cf *clearFlags) {
	fs := cmd.Flags()
	if cfg.HasComponents {
		fs.StringArrayVarP(
			&cf.components,
			"component",
			shortFlag(cfg, "component", "c"),
			nil,
			"Clear only matching components (repeatable or comma-separated)",
		)
		naja.SetMetavar(fs.Lookup("component"), "<name...>")

		if len(cfg.KnownComponents) > 0 {
			_ = cmd.RegisterFlagCompletionFunc(
				"component",
				cobra.FixedCompletions(cfg.KnownComponents, cobra.ShellCompDirectiveNoFileComp),
			)
		}
	}

	fs.BoolVarP(&cf.yes, "yes", shortFlag(cfg, "yes", "y"), false, "Skip the confirmation prompt")

	if cfg.JSONFlag == nil {
		fs.BoolVar(&cf.localJSON, "json", false, "Emit clear result as JSON")
	}
}

func validateClearArgs(cmd *cobra.Command, args []string, cfg Config, cf *clearFlags) error {
	if len(args) > 0 {
		return fmt.Errorf("validate clear args: %w", naja.NoArgs(cmd, args))
	}

	if cfg.HasComponents && cmd.Flags().Changed("component") {
		if _, err := splitComponents(cf.components); err != nil {
			return &naja.UsageError{Err: err}
		}
	}

	jsonActive := resolveJSONEnabled(cmd, cf.localJSON, cfg.JSONFlag)
	if !cf.yes && (jsonActive || !term.IsTerminal(cmd.InOrStdin())) {
		return &naja.UsageError{Err: errClearNeedsYes}
	}

	return nil
}

func runClearCommand(cmd *cobra.Command, cfg Config, cf *clearFlags) error {
	if cfg.ResolveClearFiles == nil {
		return errNoClearConfigured
	}

	selectedComps, err := resolveClearComponents(cmd, cfg, cf)
	if err != nil {
		return err
	}

	files, err := cfg.ResolveClearFiles(cmd.Context(), cmd, selectedComps)
	if err != nil {
		return err
	}

	if !cf.yes {
		confirmed, confirmErr := term.ConfirmContext(
			cmd.Context(),
			cmd.InOrStdin(),
			cmd.ErrOrStderr(),
			clearPromptText(files),
			false,
		)
		if confirmErr != nil {
			return fmt.Errorf("confirm log clear: %w", confirmErr)
		}

		if !confirmed {
			return nil
		}
	}

	cleared, err := logview.ClearFiles(files)
	if err != nil {
		return fmt.Errorf("clear log files: %w", err)
	}

	jsonActive := resolveJSONEnabled(cmd, cf.localJSON, cfg.JSONFlag)

	return writeClearOutput(cmd.OutOrStdout(), files, cleared, jsonActive, cfg.WriteJSON)
}

func resolveClearComponents(cmd *cobra.Command, cfg Config, cf *clearFlags) ([]string, error) {
	if !cfg.HasComponents || !cmd.Flags().Changed("component") {
		return nil, nil
	}

	comps, err := splitComponents(cf.components)
	if err != nil {
		return nil, &naja.UsageError{Err: err}
	}

	return comps, nil
}

func clearPromptText(files []logview.FileSpec) string {
	if len(files) == 1 {
		return fmt.Sprintf("Truncate %s and remove rotated backups?", files[0].Path)
	}

	return fmt.Sprintf("Truncate %d log files and remove rotated backups?", len(files))
}

func writeClearOutput(
	out io.Writer,
	files []logview.FileSpec,
	cleared []string,
	asJSON bool,
	customJSON func(io.Writer, any) error,
) error {
	if asJSON {
		return writeClearJSON(out, files, cleared, customJSON)
	}

	if len(cleared) == 0 {
		if _, err := fmt.Fprintln(out, "No log files to clear."); err != nil {
			return fmt.Errorf("write clear result: %w", err)
		}

		return nil
	}

	if _, err := fmt.Fprintf(out, "Cleared %d log file(s).\n", len(cleared)); err != nil {
		return fmt.Errorf("write clear result: %w", err)
	}

	return nil
}

func writeClearJSON(
	out io.Writer,
	files []logview.FileSpec,
	cleared []string,
	custom func(io.Writer, any) error,
) error {
	var payload any
	if len(files) == 1 {
		payload = map[string]any{"cleared": true, "path": files[0].Path}
	} else {
		if cleared == nil {
			cleared = []string{}
		}

		payload = map[string]any{"cleared": true, "files": cleared}
	}

	writer := term.WriteJSON
	if custom != nil {
		writer = custom
	}

	if err := writer(out, payload); err != nil {
		return fmt.Errorf("write clear json: %w", err)
	}

	return nil
}

type linesCountValue struct {
	target *int
}

func (v *linesCountValue) String() string {
	if v == nil || v.target == nil {
		return "0"
	}

	return strconv.Itoa(*v.target)
}

func (v *linesCountValue) Set(raw string) error {
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &n); err != nil ||
		strconv.Itoa(n) != strings.TrimSpace(raw) {
		return errInvalidLineCount
	}

	if n < 0 || n > logview.MaxLines {
		return errInvalidLineCount
	}

	*v.target = n

	return nil
}

func (v *linesCountValue) Type() string {
	return "count"
}
