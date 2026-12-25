package naja

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja/term"
)

const (
	metavarAnnotationKey         = "naja.metavar"
	argumentsAnnotationKey       = "naja.arguments"
	flagGroupAnnotationKey       = "naja.flag_group"
	flagGroupOrderAnnotationKey  = "naja.flag_group_order"
	flagChoicesAnnotationKey     = "naja.flag_choices"
	flagEnvAnnotationKey         = "naja.flag_env"
	flagHideDefaultAnnotationKey = "naja.flag_hide_default"
	flagDefaultTextAnnotationKey = "naja.flag_default_text"
	cleanSignalExitAnnotationKey = "naja.clean_signal_exit"
	defaultFlagGroupTitle        = "Flags"
	minHelpWidth                 = 60
	defaultHelpWidth             = 80
	minDescriptionWidth          = 20
	columnGap                    = 2
	leadingIndent                = 2
	shorthandPrefixWidth         = 4
	wrapLinesInitCap             = 2
)

var typeMetavars = map[string]string{
	"string":        "<string>",
	"int":           "<int>",
	"int8":          "<int>",
	"int16":         "<int>",
	"int32":         "<int>",
	"int64":         "<int>",
	"uint":          "<int>",
	"uint8":         "<int>",
	"uint16":        "<int>",
	"uint32":        "<int>",
	"uint64":        "<int>",
	"count":         "<int>",
	"float32":       "<float>",
	"float64":       "<float>",
	"duration":      "<duration>",
	"stringSlice":   "<string...>",
	"stringArray":   "<string...>",
	"intSlice":      "<int...>",
	"int32Slice":    "<int...>",
	"int64Slice":    "<int...>",
	"uintSlice":     "<int...>",
	"float32Slice":  "<float...>",
	"float64Slice":  "<float...>",
	"durationSlice": "<duration...>",
	"boolSlice":     "<bool...>",
	"ip":            "<ip>",
	"ipNet":         "<ip>",
	"ipSlice":       "<ip...>",
	"bytesHex":      "<bytes>",
	"bytesBase64":   "<bytes>",
}

// Argument describes a positional argument shown in the Arguments section of help output.
type Argument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type helpRow struct {
	label string
	desc  string
}

type helpSection struct {
	title string
	rows  []helpRow
}

// SetMetavar assigns an explicit metavariable placeholder (for example "<path>") to a flag.
func SetMetavar(flag *pflag.Flag, metavar string) {
	if flag == nil || metavar == "" {
		return
	}

	if !strings.HasPrefix(metavar, "<") && !strings.HasPrefix(metavar, "[") {
		metavar = "<" + metavar + ">"
	}

	setFlagAnnotation(flag, metavarAnnotationKey, metavar)
}

// SetFlagGroup assigns flag to a named local-flag help section (for example "Filter Flags").
func SetFlagGroup(flag *pflag.Flag, group string) {
	if flag == nil {
		return
	}

	trimmed := strings.TrimSuffix(strings.TrimSpace(group), ":")
	if trimmed == "" {
		if flag.Annotations != nil {
			delete(flag.Annotations, flagGroupAnnotationKey)
		}

		return
	}

	setFlagAnnotation(flag, flagGroupAnnotationKey, trimmed)
}

// SetFlagGroupOrder controls the display order of grouped local flag sections on cmd.
func SetFlagGroupOrder(cmd *cobra.Command, groups ...string) {
	if cmd == nil {
		return
	}

	cleaned := make([]string, 0, len(groups))
	for _, group := range groups {
		trimmed := strings.TrimSuffix(strings.TrimSpace(group), ":")
		if trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}

	if len(cleaned) == 0 {
		if cmd.Annotations != nil {
			delete(cmd.Annotations, flagGroupOrderAnnotationKey)
		}

		return
	}

	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return
	}

	setAnnotation(cmd, flagGroupOrderAnnotationKey, string(encoded))
}

// SetFlagChoices annotates flagName with allowed choices for help text and registers
// fixed shell completions for those choices on cmd.
func SetFlagChoices(cmd *cobra.Command, flagName string, choices ...string) {
	if cmd == nil || flagName == "" || len(choices) == 0 {
		return
	}

	flag := cmd.Flags().Lookup(flagName)
	if flag == nil {
		flag = cmd.PersistentFlags().Lookup(flagName)
	}

	if flag == nil {
		return
	}

	if flag.Annotations == nil {
		flag.Annotations = make(map[string][]string)
	}

	flag.Annotations[flagChoicesAnnotationKey] = slices.Clone(choices)
	_ = cmd.RegisterFlagCompletionFunc(
		flagName,
		cobra.FixedCompletions(choices, cobra.ShellCompDirectiveNoFileComp),
	)
}

// SetFlagEnv annotates flag with an environment variable name rendered as [env: NAME] in help.
func SetFlagEnv(flag *pflag.Flag, envVar string) {
	if flag == nil || strings.TrimSpace(envVar) == "" {
		return
	}

	setFlagAnnotation(flag, flagEnvAnnotationKey, strings.TrimSpace(envVar))
}

// HideDefault suppresses the [default: ...] suffix for flag in help and usage output.
func HideDefault(flag *pflag.Flag) {
	if flag == nil {
		return
	}

	setFlagAnnotation(flag, flagHideDefaultAnnotationKey, "true")
}

// SetDefaultText overrides the [default: ...] suffix text displayed for flag in help and usage output.
func SetDefaultText(flag *pflag.Flag, text string) {
	if flag == nil {
		return
	}

	if text == "" {
		if flag.Annotations != nil {
			delete(flag.Annotations, flagDefaultTextAnnotationKey)
		}

		return
	}

	setFlagAnnotation(flag, flagDefaultTextAnnotationKey, text)
}

// SetArguments attaches positional argument descriptions rendered in the command's help output.
func SetArguments(cmd *cobra.Command, args ...Argument) {
	if cmd == nil {
		return
	}

	if len(args) == 0 {
		if cmd.Annotations != nil {
			delete(cmd.Annotations, argumentsAnnotationKey)
		}

		return
	}

	encoded, err := json.Marshal(args)
	if err != nil {
		return
	}

	setAnnotation(cmd, argumentsAnnotationKey, string(encoded))
}

func setFlagAnnotation(flag *pflag.Flag, key string, value string) {
	if flag.Annotations == nil {
		flag.Annotations = make(map[string][]string)
	}

	flag.Annotations[key] = []string{value}
}

func renderHelp(cmd *cobra.Command, cfg applyConfig) error {
	return renderHelpOrUsage(cmd, cfg, cmd.OutOrStdout(), true)
}

func renderUsage(cmd *cobra.Command, cfg applyConfig) error {
	return renderHelpOrUsage(cmd, cfg, cmd.OutOrStderr(), false)
}

func renderHelpOrUsage(
	cmd *cobra.Command,
	cfg applyConfig,
	out io.Writer,
	includeHeader bool,
) error {
	width := resolveHelpWidth(out, cfg)
	rootName := cmd.Root().Name()

	localFlags := reorderTrailingLocalFlags(collectVisibleFlags(cmd.LocalFlags()))
	globalFlags := collectVisibleFlags(cmd.InheritedFlags())
	hasShorthand := anyHasShorthand(localFlags) || anyHasShorthand(globalFlags)

	argRows := buildArgumentRows(cmd)
	cmdSections := buildCommandSections(cmd)
	localFlagSections := buildLocalFlagSections(cmd, localFlags, hasShorthand, rootName)
	globalFlagRows := buildFlagRows(globalFlags, hasShorthand, rootName)

	gutter := maxLabelWidth(argRows, cmdSections, localFlagSections, globalFlagRows)

	var b strings.Builder

	if includeHeader {
		writeDescription(&b, cmd, width)
	}

	writeUsageSection(&b, cmd)

	if includeHeader {
		writeAliasesSection(&b, cmd)
		writeExamplesSection(&b, cmd)
	}

	if len(argRows) > 0 {
		writeRowSection(&b, "Arguments:", argRows, gutter, width)
	}

	for _, sec := range cmdSections {
		writeRowSection(&b, sec.title, sec.rows, gutter, width)
	}

	for _, sec := range localFlagSections {
		writeRowSection(&b, sec.title, sec.rows, gutter, width)
	}

	if len(globalFlagRows) > 0 {
		writeRowSection(&b, "Global Flags:", globalFlagRows, gutter, width)
	}

	if _, err := io.WriteString(out, b.String()); err != nil {
		return fmt.Errorf("write help output: %w", err)
	}

	return nil
}

func reorderTrailingLocalFlags(flags []*pflag.Flag) []*pflag.Flag {
	if len(flags) <= 1 {
		return flags
	}

	var (
		regular     = make([]*pflag.Flag, 0, len(flags))
		versionFlag *pflag.Flag
		helpFlag    *pflag.Flag
	)

	for _, f := range flags {
		switch f.Name {
		case "version":
			versionFlag = f
		case "help":
			helpFlag = f
		default:
			regular = append(regular, f)
		}
	}

	if versionFlag != nil {
		regular = append(regular, versionFlag)
	}

	if helpFlag != nil {
		regular = append(regular, helpFlag)
	}

	return regular
}

func resolveHelpWidth(out io.Writer, cfg applyConfig) int {
	fallback := cfg.defaultWidth
	if fallback <= 0 {
		fallback = defaultHelpWidth
	}

	if cfg.width > 0 {
		return max(cfg.width, minHelpWidth)
	}

	detected := term.Width(out, 0)
	if detected > 0 {
		return max(detected-1, minHelpWidth)
	}

	return max(fallback, minHelpWidth)
}

func writeDescription(b *strings.Builder, cmd *cobra.Command, width int) {
	desc := strings.TrimRight(cmd.Long, "\n")
	if desc == "" {
		desc = strings.TrimRight(cmd.Short, "\n")
	}

	if desc == "" {
		return
	}

	if strings.Contains(desc, "\n") {
		b.WriteString(desc)
		b.WriteString("\n\n")

		return
	}

	lines := wrapWords(desc, width)
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}

	b.WriteByte('\n')
}

func writeUsageSection(b *strings.Builder, cmd *cobra.Command) {
	b.WriteString("Usage:\n")

	isGroup := cmd.Annotations[groupAnnotationKey] == "true" || isRequireSubcommand(cmd.RunE)
	hasSub := cmd.HasAvailableSubCommands()
	runnable := cmd.Runnable() && !isGroup

	if runnable || !hasSub {
		fmt.Fprintf(b, "  %s\n", cmd.UseLine())
	}

	if hasSub {
		if strings.Contains(cmd.Use, " ") && !runnable {
			fmt.Fprintf(b, "  %s\n", cmd.UseLine())
		} else {
			fmt.Fprintf(b, "  %s <command> [flags]\n", cmd.CommandPath())
		}
	}
}

func isRequireSubcommand(fn func(*cobra.Command, []string) error) bool {
	if fn == nil {
		return false
	}

	return reflect.ValueOf(fn).Pointer() == reflect.ValueOf(RequireSubcommand).Pointer()
}

func writeAliasesSection(b *strings.Builder, cmd *cobra.Command) {
	if len(cmd.Aliases) == 0 {
		return
	}

	names := make([]string, 0, len(cmd.Aliases)+1)
	names = append(names, cmd.Name())
	names = append(names, cmd.Aliases...)

	fmt.Fprintf(b, "\nAliases:\n  %s\n", strings.Join(names, ", "))
}

func writeExamplesSection(b *strings.Builder, cmd *cobra.Command) {
	example := strings.TrimRight(cmd.Example, "\n")
	if example == "" {
		return
	}

	b.WriteString("\nExamples:\n")

	lines := strings.Split(example, "\n")
	needsIndent := true

	for _, line := range lines {
		if strings.TrimSpace(line) != "" {
			needsIndent = !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t")
			break
		}
	}

	for _, line := range lines {
		if needsIndent && line != "" {
			b.WriteString("  ")
		}

		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func buildArgumentRows(cmd *cobra.Command) []helpRow {
	raw := cmd.Annotations[argumentsAnnotationKey]
	if raw == "" {
		return nil
	}

	var args []Argument
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return nil
	}

	rows := make([]helpRow, 0, len(args))
	for _, arg := range args {
		rows = append(rows, helpRow{
			label: arg.Name,
			desc:  arg.Description,
		})
	}

	return rows
}

func buildCommandSections(cmd *cobra.Command) []helpSection {
	visible := collectVisibleCommands(cmd)
	if len(visible) == 0 {
		return nil
	}

	groups := cmd.Groups()
	if len(groups) == 0 {
		return []helpSection{{
			title: "Commands:",
			rows:  commandsToRows(visible),
		}}
	}

	var sections []helpSection

	grouped := make(map[string][]*cobra.Command, len(groups))

	var ungrouped []*cobra.Command

	for _, sub := range visible {
		if sub.GroupID != "" && cmd.ContainsGroup(sub.GroupID) {
			grouped[sub.GroupID] = append(grouped[sub.GroupID], sub)
		} else {
			ungrouped = append(ungrouped, sub)
		}
	}

	for _, grp := range groups {
		subs := grouped[grp.ID]
		if len(subs) == 0 {
			continue
		}

		title := ensureColon(grp.Title)
		sections = append(sections, helpSection{
			title: title,
			rows:  commandsToRows(subs),
		})
	}

	if len(ungrouped) > 0 {
		sections = append(sections, helpSection{
			title: "Additional Commands:",
			rows:  commandsToRows(ungrouped),
		})
	}

	return sections
}

func buildLocalFlagSections(
	cmd *cobra.Command,
	flags []*pflag.Flag,
	alignShorthand bool,
	rootName string,
) []helpSection {
	if len(flags) == 0 {
		return nil
	}

	hasGroups := false

	for _, f := range flags {
		if vals := f.Annotations[flagGroupAnnotationKey]; len(vals) > 0 && vals[0] != "" {
			hasGroups = true
			break
		}
	}

	if !hasGroups {
		return []helpSection{{
			title: ensureColon(defaultFlagGroupTitle),
			rows:  buildFlagRows(flags, alignShorthand, rootName),
		}}
	}

	byGroup := make(map[string][]*pflag.Flag)

	var seenOrder []string

	for _, f := range flags {
		group := defaultFlagGroupTitle
		if vals := f.Annotations[flagGroupAnnotationKey]; len(vals) > 0 && vals[0] != "" {
			group = vals[0]
		}

		if _, exists := byGroup[group]; !exists {
			seenOrder = append(seenOrder, group)
		}

		byGroup[group] = append(byGroup[group], f)
	}

	order := resolveFlagGroupOrder(cmd, seenOrder)
	sections := make([]helpSection, 0, len(order))

	for _, group := range order {
		groupFlags := byGroup[group]
		if len(groupFlags) == 0 {
			continue
		}

		sections = append(sections, helpSection{
			title: ensureColon(group),
			rows:  buildFlagRows(groupFlags, alignShorthand, rootName),
		})
	}

	return sections
}

func resolveFlagGroupOrder(cmd *cobra.Command, seenOrder []string) []string {
	var preferred []string

	if raw := cmd.Annotations[flagGroupOrderAnnotationKey]; raw != "" {
		_ = json.Unmarshal([]byte(raw), &preferred)
	}

	result := make([]string, 0, len(seenOrder))
	added := make(map[string]bool, len(seenOrder))

	for _, name := range preferred {
		if !added[name] && slices.Contains(seenOrder, name) {
			result = append(result, name)
			added[name] = true
		}
	}

	deferDefault := len(preferred) == 0 && len(seenOrder) > 1 &&
		slices.Contains(seenOrder, defaultFlagGroupTitle)

	for _, name := range seenOrder {
		if deferDefault && name == defaultFlagGroupTitle {
			continue
		}

		if !added[name] {
			result = append(result, name)
			added[name] = true
		}
	}

	if deferDefault && !added[defaultFlagGroupTitle] {
		result = append(result, defaultFlagGroupTitle)
	}

	return result
}

func ensureColon(title string) string {
	if strings.HasSuffix(title, ":") {
		return title
	}

	return title + ":"
}

func collectVisibleCommands(cmd *cobra.Command) []*cobra.Command {
	all := cmd.Commands()
	visible := make([]*cobra.Command, 0, len(all))

	for _, sub := range all {
		if sub.Hidden || sub.Deprecated != "" {
			continue
		}

		if sub.IsAvailableCommand() || sub.Name() == "help" {
			visible = append(visible, sub)
		}
	}

	return visible
}

func commandsToRows(cmds []*cobra.Command) []helpRow {
	rows := make([]helpRow, 0, len(cmds))
	for _, sub := range cmds {
		label := sub.Name()
		if len(sub.Aliases) > 0 {
			label = label + ", " + strings.Join(sub.Aliases, ", ")
		}

		rows = append(rows, helpRow{
			label: label,
			desc:  sub.Short,
		})
	}

	return rows
}

func collectVisibleFlags(fs *pflag.FlagSet) []*pflag.Flag {
	if fs == nil {
		return nil
	}

	var flags []*pflag.Flag

	fs.VisitAll(func(f *pflag.Flag) {
		if !f.Hidden {
			flags = append(flags, f)
		}
	})

	return flags
}

func anyHasShorthand(flags []*pflag.Flag) bool {
	for _, f := range flags {
		if f.Shorthand != "" && f.ShorthandDeprecated == "" {
			return true
		}
	}

	return false
}

func buildFlagRows(flags []*pflag.Flag, alignShorthand bool, rootName string) []helpRow {
	rows := make([]helpRow, 0, len(flags))
	for _, f := range flags {
		rows = append(rows, helpRow{
			label: formatFlagLabel(f, alignShorthand),
			desc:  formatFlagDescription(f, rootName),
		})
	}

	return rows
}

func formatFlagLabel(f *pflag.Flag, alignShorthand bool) string {
	var b strings.Builder

	if f.Shorthand != "" && f.ShorthandDeprecated == "" {
		b.WriteByte('-')
		b.WriteString(f.Shorthand)
		b.WriteString(", --")
		b.WriteString(f.Name)
	} else {
		if alignShorthand {
			b.WriteString(strings.Repeat(" ", shorthandPrefixWidth))
		}

		b.WriteString("--")
		b.WriteString(f.Name)
	}

	if mv := flagMetavar(f); mv != "" {
		if f.NoOptDefVal != "" {
			b.WriteString("[=")
			b.WriteString(mv)
			b.WriteByte(']')
		} else {
			b.WriteByte(' ')
			b.WriteString(mv)
		}
	}

	return b.String()
}

func flagMetavar(f *pflag.Flag) string {
	if isBoolFlag(f) {
		return ""
	}

	valType := f.Value.Type()

	if vals := f.Annotations[metavarAnnotationKey]; len(vals) > 0 && vals[0] != "" {
		return vals[0]
	}

	if strings.ContainsRune(f.Usage, '`') {
		unquotedName, _ := pflag.UnquoteUsage(f)
		if unquotedName != "" && unquotedName != valType {
			if !strings.HasPrefix(unquotedName, "<") && !strings.HasPrefix(unquotedName, "[") {
				return "<" + unquotedName + ">"
			}

			return unquotedName
		}
	}

	return inferMetavar(valType, f.Name)
}

func isBoolFlag(f *pflag.Flag) bool {
	if f == nil || f.Value == nil {
		return false
	}

	valType := f.Value.Type()
	if valType == "bool" || valType == "boolfunc" {
		return true
	}

	if valType == "count" && f.NoOptDefVal != "" {
		return true
	}

	if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
		return bf.IsBoolFlag()
	}

	return false
}

func inferMetavar(valType string, flagName string) string {
	if mv, ok := typeMetavars[valType]; ok {
		return mv
	}

	lower := strings.ToLower(valType)
	if lower == "" || lower == strings.ToLower(flagName) {
		return "<value>"
	}

	return "<" + lower + ">"
}

func formatFlagDescription(f *pflag.Flag, rootName string) string {
	name, usage := pflag.UnquoteUsage(f)
	if strings.HasPrefix(name, "<") && strings.HasSuffix(name, ">") {
		usage = stripBacktickedPlaceholder(f.Usage, name, usage)
	}

	desc := capitalizeFlagDescription(strings.TrimRight(usage, "\n"), rootName)

	var suffixes []string

	if choices := f.Annotations[flagChoicesAnnotationKey]; len(choices) > 0 &&
		!strings.Contains(desc, "[choices:") &&
		!choicesAlreadyInMetavar(f, choices) {
		suffixes = append(suffixes, fmt.Sprintf("[choices: %s]", strings.Join(choices, ", ")))
	}

	if envVars := f.Annotations[flagEnvAnnotationKey]; len(envVars) > 0 && envVars[0] != "" &&
		!strings.Contains(desc, "[env:") {
		suffixes = append(suffixes, fmt.Sprintf("[env: %s]", envVars[0]))
	}

	if defSuffix := formatDefaultSuffix(f); defSuffix != "" && !hasExistingDefault(desc) {
		suffixes = append(suffixes, defSuffix)
	}

	if len(suffixes) == 0 {
		return desc
	}

	joined := strings.Join(suffixes, " ")
	if desc == "" {
		return joined
	}

	first, rest, multi := strings.Cut(desc, "\n")
	if !multi {
		return first + " " + joined
	}

	return first + " " + joined + "\n" + rest
}

func capitalizeFlagDescription(desc string, rootName string) string {
	if desc == "" {
		return desc
	}

	firstWord := desc
	if idx := strings.IndexAny(desc, " \t\n:,"); idx >= 0 {
		firstWord = desc[:idx]
	}

	if rootName != "" && firstWord == rootName {
		return desc
	}

	if strings.ContainsAny(firstWord, "_/.=") {
		return desc
	}

	for i, r := range firstWord {
		if i > 0 && unicode.IsUpper(r) {
			return desc
		}
	}

	return capitalizeFirst(desc)
}

func stripBacktickedPlaceholder(raw string, placeholder string, unquoted string) string {
	token := "`" + placeholder + "`"
	if !strings.Contains(raw, token) {
		return unquoted
	}

	if before, after, ok := strings.Cut(raw, token); ok {
		trimmedBefore := strings.TrimRight(before, " \t")
		trimmedAfter := strings.TrimLeft(after, " \t")

		if trimmedAfter == "" || strings.HasPrefix(trimmedAfter, "(") ||
			strings.HasPrefix(trimmedAfter, "[") {
			if trimmedAfter == "" {
				return strings.TrimRight(trimmedBefore, " \t\n")
			}

			return trimmedBefore + " " + trimmedAfter
		}
	}

	trimmed := strings.TrimRight(unquoted, " \t\n")
	if before, ok := strings.CutSuffix(trimmed, placeholder); ok {
		return strings.TrimRight(before, " \t")
	}

	return unquoted
}

func hasExistingDefault(desc string) bool {
	return strings.Contains(desc, "[default:") ||
		strings.Contains(desc, "(default:") ||
		strings.Contains(desc, "(default ")
}

func choicesAlreadyInMetavar(f *pflag.Flag, choices []string) bool {
	mv := flagMetavar(f)
	if strings.Contains(mv, "|") {
		return true
	}

	return len(choices) == 1 && mv == "<"+choices[0]+">"
}

func formatDefaultSuffix(f *pflag.Flag) string {
	if f == nil {
		return ""
	}

	if vals := f.Annotations[flagHideDefaultAnnotationKey]; len(vals) > 0 && vals[0] == "true" {
		return ""
	}

	if vals := f.Annotations[cobra.BashCompOneRequiredFlag]; len(vals) > 0 && vals[0] == "true" {
		return ""
	}

	if vals := f.Annotations[flagDefaultTextAnnotationKey]; len(vals) > 0 && vals[0] != "" {
		return fmt.Sprintf("[default: %s]", vals[0])
	}

	val := f.DefValue
	if isNoiseDefault(f.Value.Type(), val) || (isBoolFlag(f) && val == "false") {
		return ""
	}

	if strings.HasSuffix(f.Value.Type(), "Slice") || strings.HasSuffix(f.Value.Type(), "Array") {
		trimmed := strings.TrimSuffix(strings.TrimPrefix(val, "["), "]")
		if trimmed == "" {
			return ""
		}

		val = trimmed
	}

	return fmt.Sprintf("[default: %s]", val)
}

func isNoiseDefault(valType string, val string) bool {
	if val == "" || val == "[]" {
		return true
	}

	switch val {
	case "false":
		return valType == "bool" || valType == "boolSlice"
	case "0":
		switch valType {
		case "int", "int8", "int16", "int32", "int64",
			"uint", "uint8", "uint16", "uint32", "uint64",
			"float32", "float64", "count":
			return true
		}
	case "0s":
		return valType == "duration"
	}

	return false
}

func maxLabelWidth(
	argRows []helpRow,
	cmdSections []helpSection,
	localFlagSections []helpSection,
	globalFlagRows []helpRow,
) int {
	maxW := 0
	update := func(rows []helpRow) {
		for _, r := range rows {
			if w := ansi.StringWidth(r.label); w > maxW {
				maxW = w
			}
		}
	}

	update(argRows)

	for _, sec := range cmdSections {
		update(sec.rows)
	}

	for _, sec := range localFlagSections {
		update(sec.rows)
	}

	update(globalFlagRows)

	return maxW
}

func writeRowSection(
	b *strings.Builder,
	title string,
	rows []helpRow,
	gutter int,
	width int,
) {
	b.WriteByte('\n')
	b.WriteString(title)
	b.WriteByte('\n')

	descCol := leadingIndent + gutter + columnGap
	descWidth := max(width-descCol, minDescriptionWidth)
	indent := strings.Repeat(" ", descCol)

	for _, row := range rows {
		labelW := ansi.StringWidth(row.label)

		b.WriteString("  ")
		b.WriteString(row.label)

		if row.desc == "" {
			b.WriteByte('\n')
			continue
		}

		pad := gutter - labelW + columnGap
		b.WriteString(strings.Repeat(" ", pad))

		if strings.Contains(row.desc, "\n") {
			lines := strings.Split(row.desc, "\n")
			b.WriteString(lines[0])
			b.WriteByte('\n')

			for _, extra := range lines[1:] {
				if extra != "" {
					b.WriteString(indent)
					b.WriteString(extra)
				}

				b.WriteByte('\n')
			}

			continue
		}

		lines := wrapWords(row.desc, descWidth)
		b.WriteString(lines[0])
		b.WriteByte('\n')

		for _, cont := range lines[1:] {
			b.WriteString(indent)
			b.WriteString(cont)
			b.WriteByte('\n')
		}
	}
}

func wrapWords(text string, maxWidth int) []string {
	if maxWidth <= 0 || ansi.StringWidth(text) <= maxWidth {
		return []string{text}
	}

	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}

	lines := make([]string, 0, wrapLinesInitCap)

	var cur strings.Builder

	curWidth := 0

	for _, word := range words {
		wordW := ansi.StringWidth(word)
		if curWidth == 0 {
			cur.WriteString(word)

			curWidth = wordW

			continue
		}

		if curWidth+1+wordW <= maxWidth {
			cur.WriteByte(' ')
			cur.WriteString(word)

			curWidth += 1 + wordW

			continue
		}

		lines = append(lines, cur.String())
		cur.Reset()
		cur.WriteString(word)

		curWidth = wordW
	}

	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}

	return lines
}
