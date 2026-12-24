package naja

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	appliedAnnotationKey         = "naja.applied"
	groupAnnotationKey           = "naja.require_subcommand"
	yieldShorthandsAnnotationKey = "naja.yield_persistent_shorthands"
	helpFlagDescription          = "Show help"
)

var (
	_                     = disableCommandSorting()
	argsProbeCmd          = &cobra.Command{Use: "__naja_args_probe__"}
	errUnknownH           = errors.New("unknown shorthand flag: 'h' in -h")
	errMissingRequiredArg = errors.New("missing required argument")
	errUnexpectedArg      = errors.New("unexpected argument")
	errUnknownCommand     = errors.New("unknown command")
)

type argsProbeError struct {
	specs []Argument
}

func (e argsProbeError) Error() string {
	return "args probe"
}

type applyConfig struct {
	width        int
	defaultWidth int
	onHelpError  func(error)
}

// Option configures how Apply sets up a Cobra command tree.
type Option func(*applyConfig)

// WithWidth forces a fixed width (at least 60 columns) for help rendering.
func WithWidth(width int) Option {
	return func(cfg *applyConfig) {
		cfg.width = width
	}
}

// WithDefaultWidth sets the fallback width used when stdout is not a TTY and COLUMNS is unset.
func WithDefaultWidth(width int) Option {
	return func(cfg *applyConfig) {
		cfg.defaultWidth = width
	}
}

// WithHelpError registers a callback invoked when writing help output fails.
func WithHelpError(fn func(error)) Option {
	return func(cfg *applyConfig) {
		cfg.onHelpError = fn
	}
}

// ConfigureSorting is retained for callers that invoke it explicitly; command sorting is
// disabled during package initialization so concurrent Cobra readers never race.
func ConfigureSorting() {}

// RequireSubcommand is a Cobra RunE handler for bare command groups that require a subcommand.
func RequireSubcommand(_ *cobra.Command, _ []string) error {
	return ErrSubcommandRequired
}

// MarkGroup configures cmd as a bare command group that requires a subcommand and defaults to NoArgs.
func MarkGroup(cmd *cobra.Command) {
	if cmd == nil {
		return
	}

	cmd.RunE = RequireSubcommand
	setAnnotation(cmd, groupAnnotationKey, "true")

	if cmd.Args == nil {
		cmd.Args = NoArgs
	}
}

// ComposeArgs combines multiple positional argument validators into one while preserving naja
// argument metadata extraction for help output.
func ComposeArgs(validators ...cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if cmd == argsProbeCmd {
			return probeComposedArgs(validators)
		}

		for _, v := range validators {
			if v == nil {
				continue
			}

			if err := v(cmd, args); err != nil {
				return err
			}
		}

		return nil
	}
}

func probeComposedArgs(validators []cobra.PositionalArgs) error {
	for _, v := range validators {
		if v == nil {
			continue
		}

		if probeErr, ok := errors.AsType[argsProbeError](v(argsProbeCmd, nil)); ok {
			return probeErr
		}
	}

	return nil
}

// ExactArgs returns a Cobra positional validator requiring exactly len(specs) arguments and
// emitting named placeholders (for example "missing required argument <file>").
func ExactArgs(specs ...Argument) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if cmd == argsProbeCmd {
			return argsProbeError{specs: specs}
		}

		if err := validateMinArgs(len(specs), specs, args); err != nil {
			return err
		}

		if len(args) > len(specs) {
			return &UsageError{
				Code: CodeInvalidArgument,
				Err:  fmt.Errorf("%w %q", errUnexpectedArg, args[len(specs)]),
			}
		}

		return nil
	}
}

// MinArgs returns a Cobra positional validator requiring at least minCount arguments and
// emitting named placeholders from specs when available.
func MinArgs(minCount int, specs ...Argument) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if cmd == argsProbeCmd {
			return argsProbeError{specs: specs}
		}

		return validateMinArgs(minCount, specs, args)
	}
}

// RangeArgs returns a Cobra positional validator requiring between minCount and maxCount
// arguments and emitting named placeholders from specs when available.
func RangeArgs(minCount int, maxCount int, specs ...Argument) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if cmd == argsProbeCmd {
			return argsProbeError{specs: specs}
		}

		if err := validateMinArgs(minCount, specs, args); err != nil {
			return err
		}

		if maxCount >= 0 && len(args) > maxCount {
			return &UsageError{
				Code: CodeInvalidArgument,
				Err:  fmt.Errorf("%w %q", errUnexpectedArg, args[maxCount]),
			}
		}

		return nil
	}
}

// NoArgs rejects any positional arguments on cmd. When cmd defines subcommands, it emits an
// unknown-command error matching Cobra's command lookup; otherwise it emits unexpected argument.
func NoArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}

	if cmd != nil && cmd.HasSubCommands() {
		return fmt.Errorf("%w %q for %q", errUnknownCommand, args[0], cmd.CommandPath())
	}

	return &UsageError{
		Code: CodeInvalidArgument,
		Err:  fmt.Errorf("%w %q", errUnexpectedArg, args[0]),
	}
}

func validateMinArgs(minCount int, specs []Argument, args []string) error {
	if len(args) >= minCount {
		return nil
	}

	idx := len(args)
	if idx < len(specs) && specs[idx].Name != "" {
		return &UsageError{
			Code: CodeInvalidArgument,
			Err:  fmt.Errorf("%w %s", errMissingRequiredArg, formatArgPlaceholder(specs[idx].Name)),
		}
	}

	return &UsageError{
		Code: CodeInvalidArgument,
		Err: fmt.Errorf(
			"%w (expected at least %d, received %d)",
			errMissingRequiredArg,
			minCount,
			len(args),
		),
	}
}

func formatArgPlaceholder(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "<") || strings.HasPrefix(trimmed, "[") {
		return trimmed
	}

	return "<" + trimmed + ">"
}

// Apply configures a Cobra command tree with silenced errors/usage, free -h, capitalized
// framework descriptions, parse-boundary argument error wrapping, and the naja help renderer.
func Apply(root *cobra.Command, opts ...Option) {
	if root == nil {
		return
	}

	ConfigureSorting()

	cfg := applyConfig{
		width:        0,
		defaultWidth: defaultHelpWidth,
		onHelpError:  nil,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		if errors.Is(err, pflag.ErrHelp) {
			return &UsageError{Err: errUnknownH}
		}

		if _, ok := errors.AsType[*UsageError](err); ok {
			return err
		}

		return &UsageError{Err: err}
	})

	root.SetHelpFunc(func(target *cobra.Command, _ []string) {
		if err := renderHelp(target, cfg); err != nil && cfg.onHelpError != nil {
			cfg.onHelpError(err)
		}
	})

	root.SetUsageFunc(func(target *cobra.Command) error {
		return renderUsage(target, cfg)
	})

	applyTree(root)
}

// BindCompletionFlag disables Cobra's default completion subcommand and adds a
// --completion <bash|zsh|fish> flag suitable for positional-root utilities.
func BindCompletionFlag(root *cobra.Command) *pflag.Flag {
	if root == nil {
		return nil
	}

	root.CompletionOptions.DisableDefaultCmd = true

	var shell string

	flag := EnumFlag(
		root,
		&shell,
		"completion",
		"",
		"",
		[]string{"bash", "zsh", "fish"},
		nil,
		"Generate shell completion script",
	)

	wrapCompletionArgs(root)
	skipPreRunOnCompletion(root)
	skipPersistentPreRunOnCompletion(root)
	wrapCompletionRun(root, &shell)

	return flag
}

func wrapCompletionArgs(root *cobra.Command) {
	origArgs := root.Args
	root.Args = func(c *cobra.Command, args []string) error {
		if c == argsProbeCmd && origArgs != nil {
			return origArgs(c, args)
		}

		if c.Flags().Changed("completion") {
			if len(args) > 0 {
				return NoArgs(c, args)
			}

			return nil
		}

		if origArgs != nil {
			return origArgs(c, args)
		}

		return nil
	}
}

func skipPreRunOnCompletion(root *cobra.Command) {
	origPreRun := root.PreRun
	origPreRunE := root.PreRunE
	root.PreRun = nil
	root.PreRunE = func(c *cobra.Command, args []string) error {
		if c.Flags().Changed("completion") {
			return nil
		}

		if origPreRun != nil {
			origPreRun(c, args)
		}

		if origPreRunE != nil {
			return origPreRunE(c, args)
		}

		return nil
	}
}

func wrapCompletionRun(root *cobra.Command, shell *string) {
	origRun := root.Run
	origRunE := root.RunE
	root.Run = nil
	root.RunE = func(c *cobra.Command, args []string) error {
		if c.Flags().Changed("completion") {
			return writeShellCompletion(c, *shell)
		}

		if origRunE != nil {
			return origRunE(c, args)
		}

		if origRun != nil {
			origRun(c, args)
			return nil
		}

		return nil
	}
}

func skipPersistentPreRunOnCompletion(root *cobra.Command) {
	origPreRun := root.PersistentPreRun
	origPreRunE := root.PersistentPreRunE

	if origPreRun == nil && origPreRunE == nil {
		return
	}

	root.PersistentPreRun = nil
	root.PersistentPreRunE = func(c *cobra.Command, args []string) error {
		// Subcommands inherit this hook and must still run it.
		if c == root && c.Flags().Changed("completion") {
			return nil
		}

		if origPreRun != nil {
			origPreRun(c, args)
		}

		if origPreRunE != nil {
			return origPreRunE(c, args)
		}

		return nil
	}
}

func writeShellCompletion(root *cobra.Command, shell string) error {
	out := root.OutOrStdout()

	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash":
		if err := root.GenBashCompletionV2(out, true); err != nil {
			return fmt.Errorf("generate bash completion: %w", err)
		}
	case "zsh":
		if err := root.GenZshCompletion(out); err != nil {
			return fmt.Errorf("generate zsh completion: %w", err)
		}
	case "fish":
		if err := root.GenFishCompletion(out, true); err != nil {
			return fmt.Errorf("generate fish completion: %w", err)
		}
	default:
		return &UsageError{
			Code: CodeInvalidArgument,
			Err:  fmt.Errorf("%w %q: expected one of bash, zsh, fish", errInvalidEnumValue, shell),
		}
	}

	return nil
}

// OrderBuiltins appends Cobra's default completion command, then doctorCmd (if non-nil),
// and finally a validated help command so doctor sits second to last and help sits last.
// When root defines command groups, unassigned builtins are placed in the final group.
func OrderBuiltins(root *cobra.Command, doctorCmd *cobra.Command) {
	if root == nil {
		return
	}

	ConfigureSorting()

	groups := root.Groups()
	hasGroups := len(groups) > 0

	lastGroupID := ""
	if hasGroups {
		lastGroupID = groups[len(groups)-1].ID
	}

	if hasGroups && doctorCmd != nil &&
		(doctorCmd.GroupID == "" || !root.ContainsGroup(doctorCmd.GroupID)) {
		doctorCmd.GroupID = lastGroupID
	}

	root.InitDefaultCompletionCmd()

	if comp := findDirectSubcommand(root, "completion"); comp != nil {
		if hasGroups && (comp.GroupID == "" || !root.ContainsGroup(comp.GroupID)) {
			comp.GroupID = lastGroupID
		}

		root.RemoveCommand(comp)
		root.AddCommand(comp)
	}

	if doctorCmd != nil {
		root.RemoveCommand(doctorCmd)
		root.AddCommand(doctorCmd)
	}

	if existingHelp := findDirectSubcommand(root, "help"); existingHelp != nil {
		root.SetHelpCommand(existingHelp)
	} else {
		root.SetHelpCommand(newSafeHelpCommand(root))
	}

	root.InitDefaultHelpCmd()

	if helpCmd := findDirectSubcommand(root, "help"); helpCmd != nil {
		if hasGroups && (helpCmd.GroupID == "" || !root.ContainsGroup(helpCmd.GroupID)) {
			helpCmd.GroupID = lastGroupID
		}

		root.RemoveCommand(helpCmd)
		root.AddCommand(helpCmd)
	}

	if root.Annotations[appliedAnnotationKey] == "true" {
		applyTree(root)
	} else {
		normalizeBuiltins(root)
	}
}

func newSafeHelpCommand(root *cobra.Command) *cobra.Command {
	return &cobra.Command{
		Use:   "help [command]",
		Short: "Help about any command",
		Long: "Help provides help for any command in the application.\n" +
			"Simply type " + root.Name() + " help [path to command] for full details.",
		ValidArgsFunction: func(
			c *cobra.Command,
			args []string,
			_ string,
		) ([]string, cobra.ShellCompDirective) {
			var completions []string

			cmd, _, err := c.Root().Find(args)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}

			for _, sub := range cmd.Commands() {
				if sub.IsAvailableCommand() || sub.Name() == "help" {
					completions = append(completions, fmt.Sprintf("%s\t%s", sub.Name(), sub.Short))
				}
			}

			return completions, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			target, remaining, err := c.Root().Find(args)
			if err != nil || target == nil || len(remaining) > 0 {
				return buildUnknownHelpTopicError(c, target, args, remaining)
			}

			target.InitDefaultHelpFlag()
			freeHelpFlag(target)

			return target.Help()
		},
	}
}

func buildUnknownHelpTopicError(
	c *cobra.Command,
	target *cobra.Command,
	args []string,
	remaining []string,
) error {
	bad := strings.Join(args, " ")
	if len(remaining) > 0 {
		bad = remaining[0]
	}

	hint := ""

	if target != nil {
		if target.SuggestionsMinimumDistance <= 0 {
			target.SuggestionsMinimumDistance = 2
		}

		if suggestions := target.SuggestionsFor(bad); len(suggestions) > 0 {
			hint = fmt.Sprintf(
				"Did you mean %q? Run '%s --help' for details.",
				suggestions[0],
				target.CommandPath(),
			)
		}
	}

	return &UsageError{
		Code: CodeInvalidArgument,
		Err: fmt.Errorf(
			"%w %q for %q",
			errUnknownCommand,
			bad,
			c.Root().CommandPath(),
		),
		Hint: hint,
	}
}

func findDirectSubcommand(root *cobra.Command, name string) *cobra.Command {
	for _, sub := range root.Commands() {
		if sub.Name() == name {
			return sub
		}
	}

	return nil
}

func disableCommandSorting() struct{} {
	cobra.EnableCommandSorting = false
	return struct{}{}
}

func applyTree(cmd *cobra.Command) {
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	cmd.Flags().SortFlags = false
	cmd.PersistentFlags().SortFlags = false

	freeHelpFlag(cmd)
	capitalizeBuiltins(cmd)

	if cmd.Annotations[yieldShorthandsAnnotationKey] == "true" {
		yieldCollidingPersistentShorthands(cmd)
	}

	if !cmd.Runnable() && cmd.HasAvailableSubCommands() {
		MarkGroup(cmd)
	}

	if cmd.Args != nil {
		maybeRegisterArgsFromValidator(cmd, cmd.Args)

		if !isWrappedArgsValidator(cmd.Args) {
			origArgs := cmd.Args
			cmd.Args = wrapArgsValidator(origArgs)
		}
	}

	setAnnotation(cmd, appliedAnnotationKey, "true")

	for _, child := range cmd.Commands() {
		applyTree(child)
	}
}

func wrapArgsValidator(origArgs cobra.PositionalArgs) cobra.PositionalArgs {
	return func(c *cobra.Command, args []string) error {
		if c == argsProbeCmd {
			return origArgs(c, args)
		}

		err := origArgs(c, args)
		if err == nil {
			return nil
		}

		var usageErr *UsageError
		if errors.As(err, &usageErr) || errors.Is(err, ErrSubcommandRequired) {
			return err
		}

		if _, ok := errors.AsType[*ExitCodeError](err); ok {
			return err
		}

		return &UsageError{Err: err}
	}
}

func isWrappedArgsValidator(fn cobra.PositionalArgs) bool {
	if fn == nil {
		return false
	}

	pc := reflect.ValueOf(fn).Pointer()
	if pc == 0 {
		return false
	}

	rf := runtime.FuncForPC(pc)
	if rf == nil {
		return false
	}

	return strings.HasPrefix(rf.Name(), "github.com/zigai/naja.wrapArgsValidator.")
}

func maybeRegisterArgsFromValidator(cmd *cobra.Command, fn cobra.PositionalArgs) {
	if fn == nil || cmd.Annotations[argumentsAnnotationKey] != "" {
		return
	}

	pc := reflect.ValueOf(fn).Pointer()
	if pc == 0 {
		return
	}

	rf := runtime.FuncForPC(pc)
	if rf == nil {
		return
	}

	name := rf.Name()
	if !strings.HasPrefix(name, "github.com/zigai/naja.ExactArgs.") &&
		!strings.HasPrefix(name, "github.com/zigai/naja.MinArgs.") &&
		!strings.HasPrefix(name, "github.com/zigai/naja.RangeArgs.") &&
		!strings.HasPrefix(name, "github.com/zigai/naja.ComposeArgs.") &&
		!strings.HasPrefix(name, "github.com/zigai/naja.BindCompletionFlag.") &&
		!strings.HasPrefix(name, "github.com/zigai/naja.wrapArgsValidator.") {
		return
	}

	probeErr, ok := errors.AsType[argsProbeError](fn(argsProbeCmd, nil))
	if !ok || len(probeErr.specs) == 0 {
		return
	}

	named := make([]Argument, 0, len(probeErr.specs))
	for _, spec := range probeErr.specs {
		if spec.Name != "" {
			spec.Name = formatArgPlaceholder(spec.Name)
			named = append(named, spec)
		}
	}

	if len(named) > 0 {
		SetArguments(cmd, named...)
	}
}

func yieldCollidingPersistentShorthands(cmd *cobra.Command) {
	if cmd == nil {
		return
	}

	claimed := make(map[string]*pflag.Flag)

	for parent := cmd.Parent(); parent != nil; parent = parent.Parent() {
		parent.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Shorthand != "" {
				claimed[f.Shorthand] = f
			}
		})
	}

	if len(claimed) == 0 {
		return
	}

	rewriteShorthands(cmd, func(f *pflag.Flag) string {
		// Once cobra has merged them, cmd.Flags() also holds the parents' own flags.
		if owner := claimed[f.Shorthand]; owner != nil && owner != f {
			return ""
		}

		return f.Shorthand
	})
}

func rewriteShorthands(cmd *cobra.Command, shorthand func(*pflag.Flag) string) {
	// pflag indexes shorthands only when a flag is added, so assigning Flag.Shorthand in place
	// leaves the old letter registered and the new one unknown.
	changed := false
	detect := func(f *pflag.Flag) {
		changed = changed || shorthand(f) != f.Shorthand
	}

	local := cmd.Flags()
	persistent := cmd.PersistentFlags()

	local.VisitAll(detect)
	persistent.VisitAll(detect)

	if !changed {
		return
	}

	// ResetFlags also drops cobra's cached flag sets, and the persistent flags with them.
	cmd.ResetFlags()
	moveFlags(cmd.Flags(), local, shorthand)
	moveFlags(cmd.PersistentFlags(), persistent, shorthand)
}

func moveFlags(dst *pflag.FlagSet, src *pflag.FlagSet, shorthand func(*pflag.Flag) string) {
	dst.Usage = src.Usage
	dst.ParseErrorsAllowlist = src.ParseErrorsAllowlist
	dst.SetNormalizeFunc(src.GetNormalizeFunc())

	// pflag has no getter for this setting.
	if field := reflect.ValueOf(src).Elem().FieldByName("interspersed"); field.IsValid() &&
		field.Kind() == reflect.Bool {
		dst.SetInterspersed(field.Bool())
	}

	sortFlags := src.SortFlags
	src.SortFlags = false // visit in declaration order

	src.VisitAll(func(f *pflag.Flag) {
		f.Shorthand = shorthand(f)
		dst.AddFlag(f)
	})

	dst.SortFlags = sortFlags
}

func normalizeBuiltins(root *cobra.Command) {
	for _, child := range root.Commands() {
		if child.Name() == "completion" || child.Name() == "help" {
			capitalizeBuiltins(child)

			for _, grand := range child.Commands() {
				capitalizeBuiltins(grand)
			}
		}
	}
}

func freeHelpFlag(cmd *cobra.Command) {
	existing := cmd.Flags().Lookup("help")
	if existing == nil {
		cmd.Flags().Bool("help", false, helpFlagDescription)
		return
	}

	rewriteShorthands(cmd, func(f *pflag.Flag) string {
		if f == existing {
			return ""
		}

		return f.Shorthand
	})

	if existing.Usage == "" || hasPrefixFold(existing.Usage, "help for ") {
		existing.Usage = helpFlagDescription
	}
}

func capitalizeBuiltins(cmd *cobra.Command) {
	if cmd.Name() == "help" || cmd.Name() == "completion" ||
		(cmd.HasParent() && cmd.Parent().Name() == "completion") {
		cmd.Short = capitalizeFirst(cmd.Short)
	}

	if flag := cmd.Flags().Lookup("no-descriptions"); flag != nil {
		flag.Usage = capitalizeFirst(flag.Usage)
	}

	if flag := cmd.Flags().Lookup("help"); flag != nil {
		if flag.Usage == "" || hasPrefixFold(flag.Usage, "help for ") {
			flag.Usage = helpFlagDescription
		} else {
			flag.Usage = capitalizeFirst(flag.Usage)
		}
	}

	if flag := cmd.Flags().Lookup("version"); flag != nil {
		flag.Usage = capitalizeFirst(flag.Usage)
	}
}

func setAnnotation(cmd *cobra.Command, key string, value string) {
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}

	cmd.Annotations[key] = value
}

func capitalizeFirst(s string) string {
	if s == "" {
		return s
	}

	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError || unicode.IsUpper(r) {
		return s
	}

	return string(unicode.ToUpper(r)) + s[size:]
}

func hasPrefixFold(s string, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}

	for i := range len(prefix) {
		a := s[i]
		b := prefix[i]

		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}

		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}

		if a != b {
			return false
		}
	}

	return true
}
