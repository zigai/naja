package clitest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja"
)

const (
	categoryCommandThreshold = 20
	nonexistentTestFlag      = "--naja-nonexistent-flag"
)

// JSONErrorValidator validates a structured error payload written to stderr in JSON mode.
type JSONErrorValidator func(stderr []byte, wantCode string) error

type contractConfig struct {
	skipVersion            bool
	skipCompletions        bool
	allowCommandGroups     bool
	execOpts               []naja.ExecOption
	jsonErrorValidator     JSONErrorValidator
	skipCompletionCommands map[string]bool
}

// ContractOption configures [AssertContract] verification behavior.
type ContractOption func(*contractConfig)

// WithSkipVersion disables verification of -V and --version flags and output.
func WithSkipVersion() ContractOption {
	return func(cfg *contractConfig) {
		cfg.skipVersion = true
	}
}

// WithSkipCompletions disables __complete completion invocation checks.
func WithSkipCompletions() ContractOption {
	return func(cfg *contractConfig) {
		cfg.skipCompletions = true
	}
}

// WithAllowCommandGroups allows structural namespace command groups even when a command has
// fewer than 20 visible subcommands (still requiring single-word headings and no catch-alls).
func WithAllowCommandGroups() ContractOption {
	return func(cfg *contractConfig) {
		cfg.allowCommandGroups = true
	}
}

// WithExecOptions forwards naja ExecOptions (such as WithErrorFormatter or WithJSONMode) to
// invocations performed inside AssertContract.
func WithExecOptions(opts ...naja.ExecOption) ContractOption {
	return func(cfg *contractConfig) {
		cfg.execOpts = append(cfg.execOpts, opts...)
	}
}

// WithJSONErrorValidator overrides JSON error envelope validation for CLIs using custom
// versioned or MCP-parity error schemas.
func WithJSONErrorValidator(fn JSONErrorValidator) ContractOption {
	return func(cfg *contractConfig) {
		cfg.jsonErrorValidator = fn
	}
}

// WithSkipCompletionCommands skips __complete invocation probes on named commands whose dynamic
// completion callbacks require external daemons or repositories unavailable in unit tests.
func WithSkipCompletionCommands(names ...string) ContractOption {
	return func(cfg *contractConfig) {
		if cfg.skipCompletionCommands == nil {
			cfg.skipCompletionCommands = make(map[string]bool, len(names))
		}

		for _, name := range names {
			if name != "" {
				cfg.skipCompletionCommands[name] = true
			}
		}
	}
}

type cmdNode struct {
	cmd     *cobra.Command
	path    []string
	label   string
	isGroup bool
}

type flagOrigin struct {
	longName string
	cmdLabel string
}

type longFlagSeen struct {
	shorthand string
	cmdLabel  string
}

type parsedFlagRow struct {
	shorthand string
	longName  string
	metavar   string
}

type leakedPaths struct {
	tmpDir  string
	homeDir string
	exePath string
}

// AssertContract verifies that the CLI tree produced by newRoot satisfies naja's CLI contract
// invariants across help output, flag conventions, command ordering, bare groups, JSON error
// envelopes, and shell completions.
func AssertContract(tb testing.TB, newRoot func() *cobra.Command, opts ...ContractOption) {
	tb.Helper()

	if newRoot == nil {
		tb.Fatal("clitest.AssertContract: newRoot must not be nil")
	}

	var cfg contractConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	root := newRoot()
	if root == nil {
		tb.Fatal("clitest.AssertContract: newRoot() returned nil")
	}

	ctx := tb.Context()

	initRootBuiltins(root)

	nodes := collectCmdNodes(root)
	helpOutputs := make(map[string]string, len(nodes))

	checkFreeShortH(tb, ctx, newRoot, nodes, cfg)
	checkHelpLastAndOutput(tb, ctx, newRoot, nodes, helpOutputs, cfg)

	if !cfg.skipVersion {
		checkVersionFlag(tb, ctx, newRoot, nodes, helpOutputs, cfg)
	}

	checkShortFlagDrift(tb, nodes)
	checkFlagContractRules(tb, nodes)
	checkCommandOrderingAndColons(tb, nodes, helpOutputs)
	checkCategoryRules(tb, nodes, helpOutputs, cfg)
	checkCapitalizedDescriptions(tb, nodes)
	checkHelpHygieneAndLeaks(tb, nodes, helpOutputs)
	checkBareGroups(tb, ctx, newRoot, nodes, helpOutputs, cfg)
	checkHumanUsageErrors(tb, ctx, newRoot, nodes, cfg)
	checkJSONErrorEnvelopes(tb, ctx, newRoot, nodes, cfg)

	if !cfg.skipCompletions {
		checkCompletions(tb, ctx, newRoot, nodes, cfg)
	}
}

func initRootBuiltins(root *cobra.Command) {
	if !root.HasSubCommands() {
		return
	}

	if findDirectSubcommand(root, "help") == nil {
		root.InitDefaultHelpCmd()
	}

	if !root.CompletionOptions.DisableDefaultCmd {
		root.InitDefaultCompletionCmd()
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

func collectCmdNodes(root *cobra.Command) []cmdNode {
	var nodes []cmdNode

	var walk func(cmd *cobra.Command, path []string)

	walk = func(cmd *cobra.Command, path []string) {
		label := cmd.CommandPath()
		if label == "" {
			label = cmd.Name()
		}

		nodes = append(nodes, cmdNode{
			cmd:     cmd,
			path:    slices.Clone(path),
			label:   label,
			isGroup: isGroupCommand(cmd),
		})

		for _, sub := range visibleSubcommands(cmd) {
			walk(sub, append(slices.Clone(path), sub.Name()))
		}
	}

	walk(root, nil)

	return nodes
}

func visibleSubcommands(cmd *cobra.Command) []*cobra.Command {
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

func isGroupCommand(cmd *cobra.Command) bool {
	if cmd.Annotations["naja.require_subcommand"] == "true" {
		return true
	}

	if cmd.RunE != nil &&
		reflect.ValueOf(cmd.RunE).Pointer() == reflect.ValueOf(naja.RequireSubcommand).Pointer() {
		return true
	}

	return !cmd.Runnable() && cmd.HasAvailableSubCommands()
}

func checkFreeShortH(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		if f := lookupShorthandAny(node.cmd, "h"); f != nil && f.Name == "help" {
			tb.Errorf("command %q binds -h to --help; -h must remain free", node.label)
		}

		if f := lookupFlagAny(node.cmd, "help"); f != nil && f.Shorthand == "h" {
			tb.Errorf("command %q binds -h to --help; -h must remain free", node.label)
		}

		if node.cmd.DisableFlagParsing || lookupShorthandAny(node.cmd, "h") != nil {
			continue
		}

		args := append(slices.Clone(node.path), "-h")
		res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)

		if res.ExitCode != naja.ExitUsage {
			tb.Errorf(
				"command %q -h exit = %d, want %d (stderr=%q)",
				node.label,
				res.ExitCode,
				naja.ExitUsage,
				res.Stderr,
			)
		}

		if res.Stdout != "" {
			tb.Errorf("command %q -h stdout = %q, want empty", node.label, res.Stdout)
		}

		if strings.TrimSpace(res.Stderr) == "" ||
			(!strings.Contains(res.Stderr, "--help") && !strings.Contains(res.Stderr, "hint")) {
			tb.Errorf("command %q -h stderr = %q, want error and help hint", node.label, res.Stderr)
		}
	}
}

func checkHelpLastAndOutput(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	helpOutputs map[string]string,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		if node.cmd.DisableFlagParsing {
			continue
		}

		args := append(slices.Clone(node.path), "--help")
		res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)
		helpOutputs[node.label] = res.Stdout

		validateSingleCmdHelp(tb, node, res)
	}
}

func validateSingleCmdHelp(tb testing.TB, node cmdNode, res Result) {
	tb.Helper()

	if res.ExitCode != naja.ExitOK {
		tb.Errorf(
			"command %q --help exit = %d, want 0 (stderr=%q)",
			node.label,
			res.ExitCode,
			res.Stderr,
		)
	}

	if res.Stderr != "" {
		tb.Errorf("command %q --help stderr = %q, want empty", node.label, res.Stderr)
	}

	if strings.TrimSpace(res.Stdout) == "" {
		tb.Errorf("command %q --help produced empty stdout", node.label)
		return
	}

	orderedSections := parseOrderedHelpSections(res.Stdout)

	helpSectionRows, lastFlagTitle, foundHelp := inspectHelpFlagSections(
		tb,
		node.label,
		orderedSections,
	)
	if !foundHelp || len(helpSectionRows) == 0 {
		tb.Errorf("command %q --help missing local flag section containing --help", node.label)
		return
	}

	last := helpSectionRows[len(helpSectionRows)-1]
	if last.longName != "help" {
		tb.Errorf(
			"command %q --help is not last in %s (last=%q)",
			node.label,
			lastFlagTitle,
			last.longName,
		)
	}

	verFlag := node.cmd.Flags().Lookup("version")
	if verFlag != nil && !verFlag.Hidden {
		if len(helpSectionRows) < 2 ||
			helpSectionRows[len(helpSectionRows)-2].longName != "version" {
			tb.Errorf(
				"command %q --version must immediately precede --help in %s",
				node.label,
				lastFlagTitle,
			)
		}
	}
}

func inspectHelpFlagSections(
	tb testing.TB,
	label string,
	orderedSections []orderedHelpSection,
) ([]parsedFlagRow, string, bool) {
	tb.Helper()

	var (
		helpSectionRows []parsedFlagRow
		lastFlagTitle   string
		foundHelp       bool
	)

	for _, sec := range orderedSections {
		if sec.title == "Usage:" || sec.title == "Aliases:" || sec.title == "Examples:" ||
			sec.title == "Arguments:" || sec.title == "Commands:" {
			continue
		}

		rows := parseFlagRows(sec.lines)
		if len(rows) == 0 {
			continue
		}

		for _, row := range rows {
			if row.shorthand == "h" && row.longName == "help" {
				tb.Errorf(
					"command %q --help renders -h, --help in %s; -h must remain free",
					label,
					sec.title,
				)
			}

			if row.longName == "help" && sec.title != "Global Flags:" {
				foundHelp = true
				helpSectionRows = rows
				lastFlagTitle = sec.title
			}
		}
	}

	return helpSectionRows, lastFlagTitle, foundHelp
}

func checkVersionFlag(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	helpOutputs map[string]string,
	cfg contractConfig,
) {
	tb.Helper()

	if len(nodes) > 0 {
		rootNode := nodes[0]
		if rootNode.cmd.Version == "" && rootNode.cmd.NonInheritedFlags().Lookup("version") == nil {
			tb.Errorf(
				"root command %q is missing -V, --version (pass WithSkipVersion to opt out)",
				rootNode.label,
			)
		}
	}

	for _, node := range nodes {
		checkCommandVersionFlag(tb, ctx, newRoot, node, helpOutputs, cfg)
	}
}

func checkCommandVersionFlag(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	node cmdNode,
	helpOutputs map[string]string,
	cfg contractConfig,
) {
	tb.Helper()

	verFlag := node.cmd.NonInheritedFlags().Lookup("version")
	if node.cmd.Version == "" && verFlag == nil {
		return
	}

	if verFlag != nil && verFlag.Shorthand != "V" {
		tb.Errorf(
			"command %q --version shorthand = %q, want \"V\"",
			node.label,
			verFlag.Shorthand,
		)
	}

	if vFlag := node.cmd.NonInheritedFlags().ShorthandLookup("v"); vFlag != nil &&
		vFlag.Name == "version" {
		tb.Errorf("command %q binds -v to --version; must use -V", node.label)
	}

	if strings.Contains(helpOutputs[node.label], "-v, --version") {
		tb.Errorf("command %q --help renders -v, --version; must use -V", node.label)
	}

	for _, flag := range []string{"-V", "--version"} {
		res := RunWithOptions(
			ctx,
			newRoot(),
			"",
			append(slices.Clone(node.path), flag),
			cfg.execOpts...,
		)
		if res.ExitCode != naja.ExitOK || strings.TrimSpace(res.Stdout) == "" ||
			res.Stderr != "" {
			tb.Errorf(
				"command %q %s = (exit=%d stdout=%q stderr=%q), want exit 0 on stdout",
				node.label,
				flag,
				res.ExitCode,
				res.Stdout,
				res.Stderr,
			)
		}
	}
}

func checkShortFlagDrift(tb testing.TB, nodes []cmdNode) {
	tb.Helper()

	shortOwners := make(map[string]flagOrigin)
	longUses := make(map[string][]longFlagSeen)

	for _, node := range nodes {
		isScopedLogs := isLogsNamespaceCommand(node.cmd)
		persistentShorts := collectAncestorPersistentShorthands(node.cmd)

		node.cmd.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden {
				return
			}

			if f.Shorthand != "" {
				if owner, collides := persistentShorts[f.Shorthand]; collides && owner != f.Name {
					tb.Errorf(
						"flag --%s (-%s) on %q collides with inherited persistent flag --%s",
						f.Name,
						f.Shorthand,
						node.label,
						owner,
					)
				}
			}

			if isScopedLogs && isStandardLogsScopedFlag(f.Name, f.Shorthand) {
				if !isSingleASCIILetter(f.Shorthand) {
					tb.Errorf(
						"flag --%s on %q shorthand %q must be 1 ASCII letter",
						f.Name,
						node.label,
						f.Shorthand,
					)
				}

				return
			}

			recordFlagShorthand(tb, node.label, f, shortOwners, longUses)
		})
	}

	checkLongFlagConsistency(tb, longUses)
}

func isLogsNamespaceCommand(cmd *cobra.Command) bool {
	for cur := cmd; cur != nil; cur = cur.Parent() {
		if cur.Annotations["naja.yield_persistent_shorthands"] == "true" {
			return true
		}

		if cur.Name() == "logs" {
			return true
		}
	}

	return false
}

func isStandardLogsScopedFlag(name string, shorthand string) bool {
	if shorthand == "" {
		return false
	}

	switch name {
	case "lines":
		return shorthand == "n"
	case "level":
		return shorthand == "l"
	case "since":
		return shorthand == "s"
	case "grep":
		return shorthand == "g"
	case "ignore-case":
		return shorthand == "i"
	case "component":
		return shorthand == "c"
	case "watch":
		return shorthand == "w"
	default:
		return false
	}
}

func collectAncestorPersistentShorthands(cmd *cobra.Command) map[string]string {
	out := make(map[string]string)

	for parent := cmd.Parent(); parent != nil; parent = parent.Parent() {
		parent.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden && f.Shorthand != "" {
				out[f.Shorthand] = f.Name
			}
		})
	}

	return out
}

func checkFlagContractRules(tb testing.TB, nodes []cmdNode) {
	tb.Helper()

	for _, node := range nodes {
		if len(node.path) >= 2 && node.cmd.Name() == "doctor" {
			if len(nodes) == 0 || findDirectSubcommand(nodes[0].cmd, "doctor") == nil {
				tb.Errorf(
					"command %q buries doctor under a subcommand; doctor must be top-level",
					node.label,
				)
			}
		}

		hasLocalJSON := node.cmd.LocalFlags().Lookup("json") != nil

		hasLocalFormat := node.cmd.LocalFlags().Lookup("format") != nil
		if hasLocalJSON && hasLocalFormat {
			tb.Errorf("command %q defines both --json and --format; pick one", node.label)
		}

		inheritedNames := make(map[string]bool)

		node.cmd.InheritedFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden {
				inheritedNames[f.Name] = true
			}
		})

		node.cmd.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
			checkLocalFlagContract(tb, node.label, f, inheritedNames)
		})
	}
}

func checkLocalFlagContract(
	tb testing.TB,
	label string,
	f *pflag.Flag,
	inheritedNames map[string]bool,
) {
	tb.Helper()

	if f.Hidden {
		return
	}

	if isForbiddenBooleanNegation(f.Name) {
		tb.Errorf("command %q defines forbidden boolean negation --%s", label, f.Name)
	}

	if f.Name == "plain" {
		tb.Errorf("command %q defines --plain; plain text must be the default", label)
	}

	if isSecretFlagName(f.Name) {
		tb.Errorf(
			"command %q accepts secret via CLI flag --%s; read secrets from stdin, file, or env",
			label,
			f.Name,
		)
	}

	if inheritedNames[f.Name] && f.Name != "help" {
		tb.Errorf(
			"command %q local flag --%s duplicates inherited persistent flag",
			label,
			f.Name,
		)
	}
}

func isForbiddenBooleanNegation(name string) bool {
	switch name {
	case "no-json", "no-dry-run", "no-force", "no-yes", "no-all", "no-fix":
		return true
	default:
		return false
	}
}

func isSecretFlagName(name string) bool {
	switch strings.ToLower(name) {
	case "token", "password", "passwd", "secret", "api-key", "apikey",
		"auth-token", "access-token", "private-key":
		return true
	default:
		return false
	}
}

func recordFlagShorthand(
	tb testing.TB,
	cmdLabel string,
	f *pflag.Flag,
	shortOwners map[string]flagOrigin,
	longUses map[string][]longFlagSeen,
) {
	tb.Helper()

	if isReservedLongOnly(f.Name) && f.Shorthand != "" {
		tb.Errorf(
			"flag --%s on %q must remain long-only, got -%s",
			f.Name,
			cmdLabel,
			f.Shorthand,
		)
	}

	if f.Shorthand != "" {
		if !isSingleASCIILetter(f.Shorthand) {
			tb.Errorf(
				"flag --%s on %q shorthand %q must be 1 ASCII letter",
				f.Name,
				cmdLabel,
				f.Shorthand,
			)
		}

		if prev, ok := shortOwners[f.Shorthand]; ok && prev.longName != f.Name {
			tb.Errorf(
				"short flag -%s maps to both --%s (%s) and --%s (%s)",
				f.Shorthand,
				prev.longName,
				prev.cmdLabel,
				f.Name,
				cmdLabel,
			)
		} else if !ok {
			shortOwners[f.Shorthand] = flagOrigin{
				longName: f.Name,
				cmdLabel: cmdLabel,
			}
		}
	}

	longUses[f.Name] = append(longUses[f.Name], longFlagSeen{
		shorthand: f.Shorthand,
		cmdLabel:  cmdLabel,
	})
}

func checkLongFlagConsistency(tb testing.TB, longUses map[string][]longFlagSeen) {
	tb.Helper()

	for longName, seen := range longUses {
		hasShort := false
		expected := ""

		for _, item := range seen {
			if item.shorthand != "" {
				hasShort = true
				expected = item.shorthand

				break
			}
		}

		if !hasShort {
			continue
		}

		for _, item := range seen {
			if item.shorthand != expected {
				tb.Errorf(
					"flag --%s has inconsistent shorthand: %q on %s vs %q",
					longName,
					item.shorthand,
					item.cmdLabel,
					expected,
				)
			}
		}
	}
}

func isReservedLongOnly(name string) bool {
	if strings.HasPrefix(name, "no-") {
		return true
	}

	switch name {
	case "json", "format", "yaml", "csv":
		return true
	default:
		return false
	}
}

func isSingleASCIILetter(s string) bool {
	if len(s) != 1 {
		return false
	}

	c := s[0]

	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func checkCommandOrderingAndColons(
	tb testing.TB,
	nodes []cmdNode,
	helpOutputs map[string]string,
) {
	tb.Helper()

	if cobra.EnableCommandSorting {
		tb.Error("cobra.EnableCommandSorting must be false to preserve command order")
	}

	for _, node := range nodes {
		if strings.Contains(node.cmd.Name(), ":") {
			tb.Errorf("command %q contains forbidden ':' in subcommand name", node.label)
		}

		visible := visibleSubcommands(node.cmd)
		if len(visible) == 0 {
			continue
		}

		names := make([]string, 0, len(visible))
		for _, sub := range visible {
			names = append(names, sub.Name())
		}

		checkBuiltinCommandPositions(tb, node.label, names)
		checkRenderedCommandOrder(tb, node, visible, names, helpOutputs[node.label])
	}
}

func checkBuiltinCommandPositions(tb testing.TB, label string, names []string) {
	tb.Helper()

	helpIdx := slices.Index(names, "help")
	if helpIdx != -1 && helpIdx != len(names)-1 {
		tb.Errorf(
			"help subcommand on %q is at index %d, want last (%d): %v",
			label,
			helpIdx,
			len(names)-1,
			names,
		)
	}

	docIdx := slices.Index(names, "doctor")
	if docIdx != -1 {
		wantIdx := len(names) - 1
		if helpIdx != -1 {
			wantIdx = len(names) - 2
		}

		if docIdx != wantIdx {
			tb.Errorf(
				"doctor subcommand on %q is at index %d, want %d: %v",
				label,
				docIdx,
				wantIdx,
				names,
			)
		}
	}
}

func checkRenderedCommandOrder(
	tb testing.TB,
	node cmdNode,
	visible []*cobra.Command,
	names []string,
	helpText string,
) {
	tb.Helper()

	sections := parseHelpSections(helpText)
	groups := node.cmd.Groups()

	if len(groups) == 0 {
		rendered := parseCommandSectionNames(sections["Commands:"])
		if !slices.Equal(rendered, names) {
			tb.Errorf(
				"command %q rendered --help order %v != cmd.Commands() order %v",
				node.label,
				rendered,
				names,
			)
		}

		return
	}

	for _, grp := range groups {
		var expected []string

		for _, sub := range visible {
			if sub.GroupID == grp.ID {
				expected = append(expected, sub.Name())
			}
		}

		if len(expected) == 0 {
			continue
		}

		title := strings.TrimSuffix(grp.Title, ":") + ":"

		rendered := parseCommandSectionNames(sections[title])
		if !slices.Equal(rendered, expected) {
			tb.Errorf(
				"command %q group %q rendered order %v != cmd.Commands() order %v",
				node.label,
				grp.Title,
				rendered,
				expected,
			)
		}
	}
}

func checkCategoryRules(
	tb testing.TB,
	nodes []cmdNode,
	helpOutputs map[string]string,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		visible := visibleSubcommands(node.cmd)
		groups := node.cmd.Groups()

		if !cfg.allowCommandGroups && len(visible) < categoryCommandThreshold && len(groups) > 0 {
			tb.Errorf(
				"command %q has %d visible subcommands (< %d) but defines %d Groups()",
				node.label,
				len(visible),
				categoryCommandThreshold,
				len(groups),
			)
		}

		if len(groups) == 0 {
			continue
		}

		for _, grp := range groups {
			heading := strings.TrimSuffix(strings.TrimSpace(grp.Title), ":")
			if heading == "" || strings.ContainsAny(heading, " \t\n\r") {
				tb.Errorf(
					"command %q group heading %q must be a single word",
					node.label,
					grp.Title,
				)
			}
		}

		for _, sub := range visible {
			if sub.GroupID == "" || !node.cmd.ContainsGroup(sub.GroupID) {
				tb.Errorf(
					"visible subcommand %q on %q has unassigned or invalid GroupID %q",
					sub.Name(),
					node.label,
					sub.GroupID,
				)
			}
		}

		if strings.Contains(helpOutputs[node.label], "Additional Commands:") {
			tb.Errorf("command %q --help emitted forbidden \"Additional Commands:\"", node.label)
		}
	}
}

func checkCapitalizedDescriptions(tb testing.TB, nodes []cmdNode) {
	tb.Helper()

	for i, node := range nodes {
		desc := node.cmd.Short
		if i == 0 && strings.TrimSpace(desc) == "" {
			desc = node.cmd.Long
		}

		if !startsWithUpper(desc) {
			tb.Errorf(
				"command %q Short description %q must start with an uppercase letter",
				node.label,
				node.cmd.Short,
			)
		}

		node.cmd.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden {
				return
			}

			_, usage := pflag.UnquoteUsage(f)
			if !startsWithUpper(usage) {
				tb.Errorf(
					"flag --%s on %q Usage %q must start with an uppercase letter",
					f.Name,
					node.label,
					f.Usage,
				)
			}
		})
	}
}

func startsWithUpper(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}

	r, _ := utf8.DecodeRuneInString(trimmed)

	return r != utf8.RuneError && unicode.IsUpper(r)
}

func checkHelpHygieneAndLeaks(
	tb testing.TB,
	nodes []cmdNode,
	helpOutputs map[string]string,
) {
	tb.Helper()

	leaks := collectLeakedPaths()
	forbidden := []string{
		"[=true|false]",
		"<bool>",
		"[default: false]",
		"[default: 0]",
		"[default: 0s]",
		"[default: ]",
		"[default: []]",
		"(default ",
	}

	for _, node := range nodes {
		helpText := helpOutputs[node.label]
		if helpText == "" {
			continue
		}

		for _, bad := range forbidden {
			if strings.Contains(helpText, bad) {
				tb.Errorf("command %q --help contains forbidden %q", node.label, bad)
			}
		}

		checkRenderedFlagStutter(tb, node.label, helpText)
		checkFlagDefaultLeaks(tb, node, helpText, leaks)
	}
}

func checkRenderedFlagStutter(tb testing.TB, label string, helpText string) {
	tb.Helper()

	sections := parseHelpSections(helpText)
	for title, lines := range sections {
		if title != "Flags:" && title != "Global Flags:" && !strings.HasSuffix(title, " Flags:") {
			continue
		}

		for _, row := range parseFlagRows(lines) {
			if row.metavar == "" {
				continue
			}

			inner := strings.TrimSuffix(
				strings.Trim(row.metavar, "<>[]"),
				"...",
			)
			if inner != "" &&
				strings.EqualFold(inner, row.longName) &&
				!isStandardTypeMetavar(inner) {
				tb.Errorf(
					"flag --%s on %q repeats flag name in metavar %s",
					row.longName,
					label,
					row.metavar,
				)
			}
		}
	}
}

func isStandardTypeMetavar(name string) bool {
	switch strings.ToLower(name) {
	case "string", "int", "float", "duration", "path", "dir", "ip", "bytes":
		return true
	default:
		return false
	}
}

func collectLeakedPaths() leakedPaths {
	var paths leakedPaths

	paths.tmpDir = cleanPathForLeakCheck(os.TempDir())

	if home, err := os.UserHomeDir(); err == nil {
		paths.homeDir = cleanPathForLeakCheck(home)
	}

	if exe, err := os.Executable(); err == nil {
		paths.exePath = cleanPathForLeakCheck(exe)
	}

	return paths
}

func cleanPathForLeakCheck(p string) string {
	cleaned := strings.TrimSpace(p)
	if cleaned == "" {
		return ""
	}

	cleaned = filepath.Clean(cleaned)
	if len(cleaned) <= 1 {
		return ""
	}

	return cleaned
}

func checkFlagDefaultLeaks(
	tb testing.TB,
	node cmdNode,
	helpText string,
	leaks leakedPaths,
) {
	tb.Helper()

	node.cmd.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
		if f.Hidden {
			return
		}

		displayed := effectiveDefaultDisplay(f)
		if leaked := matchLeakedPath(displayed, leaks); leaked != "" {
			tb.Errorf(
				"flag --%s on %q default %q leaks host path %q",
				f.Name,
				node.label,
				displayed,
				leaked,
			)
		}
	})

	for line := range strings.SplitSeq(helpText, "\n") {
		idx := strings.Index(line, "[default: ")
		if idx < 0 {
			continue
		}

		segment := line[idx:]
		if leaked := matchLeakedPath(segment, leaks); leaked != "" {
			tb.Errorf("command %q --help leaks host path %q in %q", node.label, leaked, segment)
		}
	}
}

func effectiveDefaultDisplay(f *pflag.Flag) string {
	if vals := f.Annotations["naja.flag_hide_default"]; len(vals) > 0 && vals[0] == "true" {
		return ""
	}

	if vals := f.Annotations["naja.flag_default_text"]; len(vals) > 0 && vals[0] != "" {
		return vals[0]
	}

	return f.DefValue
}

func matchLeakedPath(s string, leaks leakedPaths) string {
	if s == "" {
		return ""
	}

	for _, candidate := range []string{leaks.tmpDir, leaks.homeDir, leaks.exePath} {
		if candidate != "" && strings.Contains(s, candidate) {
			return candidate
		}
	}

	return ""
}

func checkBareGroups(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	helpOutputs map[string]string,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		if !node.isGroup {
			continue
		}

		res := RunWithOptions(ctx, newRoot(), "", node.path, cfg.execOpts...)
		if res.ExitCode != naja.ExitUsage {
			tb.Errorf(
				"bare group %q exit = %d, want %d (stderr=%q)",
				node.label,
				res.ExitCode,
				naja.ExitUsage,
				res.Stderr,
			)
		}

		if res.Stderr != "" {
			tb.Errorf("bare group %q stderr = %q, want empty", node.label, res.Stderr)
		}

		if !strings.Contains(res.Stdout, "Usage:") {
			tb.Errorf("bare group %q stdout missing Usage: help (%q)", node.label, res.Stdout)
		} else if want := helpOutputs[node.label]; want != "" && res.Stdout != want {
			tb.Errorf("bare group %q stdout does not match --help output", node.label)
		}
	}
}

func checkHumanUsageErrors(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		if node.cmd.DisableFlagParsing {
			continue
		}

		args := append(slices.Clone(node.path), nonexistentTestFlag)
		res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)

		if res.ExitCode != naja.ExitUsage {
			tb.Errorf(
				"command %q %s exit = %d, want %d (stderr=%q)",
				node.label,
				nonexistentTestFlag,
				res.ExitCode,
				naja.ExitUsage,
				res.Stderr,
			)
		}

		if res.Stdout != "" {
			tb.Errorf(
				"command %q %s stdout = %q, want empty",
				node.label,
				nonexistentTestFlag,
				res.Stdout,
			)
		}

		if strings.ContainsRune(res.Stderr, '\x1b') {
			tb.Errorf(
				"command %q %s stderr contains ANSI escapes in non-TTY run",
				node.label,
				nonexistentTestFlag,
			)
		}

		if !strings.Contains(res.Stderr, "Usage:") && !strings.Contains(res.Stderr, "\"error\"") {
			tb.Errorf(
				"command %q %s stderr missing concise Usage: line (%q)",
				node.label,
				nonexistentTestFlag,
				res.Stderr,
			)
		}
	}
}

func checkJSONErrorEnvelopes(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		hasJSON := definesFlag(node.cmd, "json")
		hasFormat := definesFlag(node.cmd, "format") && formatSupportsJSON(node.cmd)

		if !hasJSON && !hasFormat {
			continue
		}

		if node.isGroup && hasJSON {
			args := append(slices.Clone(node.path), "--json")
			res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)
			assertJSONErrorResult(
				tb,
				node.label+" --json",
				res,
				naja.CodeMissingSubcommand,
				cfg.jsonErrorValidator,
			)
		}

		if node.isGroup && hasFormat {
			args := append(slices.Clone(node.path), "--format", "json")
			res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)
			assertJSONErrorResult(
				tb,
				node.label+" --format json",
				res,
				naja.CodeMissingSubcommand,
				cfg.jsonErrorValidator,
			)
		}

		if node.cmd.DisableFlagParsing {
			continue
		}

		if hasJSON {
			args := append(slices.Clone(node.path), "--json", nonexistentTestFlag)
			res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)
			assertJSONErrorResult(
				tb,
				node.label+" --json "+nonexistentTestFlag,
				res,
				naja.CodeInvalidArgument,
				cfg.jsonErrorValidator,
			)
		}

		if hasFormat {
			args := append(slices.Clone(node.path), "--format", "json", nonexistentTestFlag)
			res := RunWithOptions(ctx, newRoot(), "", args, cfg.execOpts...)
			assertJSONErrorResult(
				tb,
				node.label+" --format json "+nonexistentTestFlag,
				res,
				naja.CodeInvalidArgument,
				cfg.jsonErrorValidator,
			)
		}
	}
}

func assertJSONErrorResult(
	tb testing.TB,
	desc string,
	res Result,
	wantCode string,
	customValidator JSONErrorValidator,
) {
	tb.Helper()

	if res.ExitCode != naja.ExitUsage {
		tb.Errorf(
			"%s exit = %d, want %d (stderr=%q)",
			desc,
			res.ExitCode,
			naja.ExitUsage,
			res.Stderr,
		)
	}

	if res.Stdout != "" {
		tb.Errorf("%s stdout = %q, want empty", desc, res.Stdout)
	}

	if strings.ContainsRune(res.Stderr, '\x1b') {
		tb.Errorf("%s stderr contains ANSI escapes: %q", desc, res.Stderr)
	}

	if customValidator != nil {
		if err := customValidator([]byte(res.Stderr), wantCode); err != nil {
			tb.Errorf("%s custom JSON error validation failed: %v (%q)", desc, err, res.Stderr)
		}

		return
	}

	var env struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	if err := json.Unmarshal([]byte(res.Stderr), &env); err != nil {
		tb.Errorf("%s stderr is invalid JSON: %v (%q)", desc, err, res.Stderr)
		return
	}

	if env.Error == nil {
		tb.Errorf("%s JSON missing error object: %q", desc, res.Stderr)
		return
	}

	if env.Error.Code != wantCode {
		tb.Errorf("%s error.code = %q, want %q", desc, env.Error.Code, wantCode)
	}

	if strings.TrimSpace(env.Error.Message) == "" {
		tb.Errorf("%s error.message is empty", desc)
	}
}

func formatSupportsJSON(cmd *cobra.Command) bool {
	f := lookupFlagAny(cmd, "format")
	if f == nil {
		return false
	}

	choices := f.Annotations["naja.flag_choices"]
	if len(choices) == 0 {
		return strings.EqualFold(strings.TrimSpace(f.DefValue), "json")
	}

	for _, c := range choices {
		if strings.EqualFold(c, "json") {
			return true
		}
	}

	return false
}

func checkCompletions(
	tb testing.TB,
	ctx context.Context,
	newRoot func() *cobra.Command,
	nodes []cmdNode,
	cfg contractConfig,
) {
	tb.Helper()

	for _, node := range nodes {
		if cfg.skipCompletionCommands[node.cmd.Name()] || cfg.skipCompletionCommands[node.label] {
			continue
		}

		r := newRoot()
		executed := ""
		installRunSpy(r, &executed)

		args := make([]string, 0, len(node.path)+2)
		args = append(args, cobra.ShellCompRequestCmd)
		args = append(args, node.path...)
		args = append(args, "")

		res := RunWithOptions(ctx, r, "", args, cfg.execOpts...)
		if res.ExitCode != naja.ExitOK {
			tb.Errorf(
				"__complete for %q exit = %d, want 0 (stderr=%q)",
				node.label,
				res.ExitCode,
				res.Stderr,
			)
		}

		if executed != "" {
			tb.Errorf(
				"__complete for %q executed Run/RunE handler on %q",
				node.label,
				executed,
			)
		}
	}
}

func installRunSpy(cmd *cobra.Command, executed *string) {
	origRun := cmd.Run
	if origRun != nil {
		cmd.Run = func(c *cobra.Command, args []string) {
			*executed = c.CommandPath()

			origRun(c, args)
		}
	}

	origRunE := cmd.RunE
	if origRunE != nil {
		cmd.RunE = func(c *cobra.Command, args []string) error {
			*executed = c.CommandPath()

			return origRunE(c, args)
		}
	}

	for _, sub := range cmd.Commands() {
		installRunSpy(sub, executed)
	}
}

func definesFlag(cmd *cobra.Command, name string) bool {
	return lookupFlagAny(cmd, name) != nil
}

func lookupFlagAny(cmd *cobra.Command, name string) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.Lookup(name); f != nil {
			return f
		}
	}

	return nil
}

func lookupShorthandAny(cmd *cobra.Command, short string) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.ShorthandLookup(short); f != nil {
			return f
		}
	}

	return nil
}

type orderedHelpSection struct {
	title string
	lines []string
}

func parseOrderedHelpSections(helpText string) []orderedHelpSection {
	var sections []orderedHelpSection

	inStructural := false
	curIdx := -1

	for line := range strings.SplitSeq(helpText, "\n") {
		if !inStructural {
			if line == "Usage:" {
				inStructural = true

				sections = append(sections, orderedHelpSection{title: line})
				curIdx = 0
			}

			continue
		}

		if line != "" && line[0] != ' ' && line[0] != '\t' && strings.HasSuffix(line, ":") {
			sections = append(sections, orderedHelpSection{title: line})
			curIdx = len(sections) - 1

			continue
		}

		if curIdx >= 0 {
			sections[curIdx].lines = append(sections[curIdx].lines, line)
		}
	}

	return sections
}

func parseHelpSections(helpText string) map[string][]string {
	ordered := parseOrderedHelpSections(helpText)
	sections := make(map[string][]string, len(ordered))

	for _, sec := range ordered {
		sections[sec.title] = append(sections[sec.title], sec.lines...)
	}

	return sections
}

func parseFlagRows(lines []string) []parsedFlagRow {
	var rows []parsedFlagRow

	for _, line := range lines {
		if !strings.HasPrefix(line, "  -") && !strings.HasPrefix(line, "      --") {
			continue
		}

		trimmed := strings.TrimSpace(line)

		label, _, _ := strings.Cut(trimmed, "  ")

		shorthand := ""
		rest := label

		if strings.HasPrefix(rest, "-") && len(rest) > 2 && rest[1] != '-' && rest[2] == ',' {
			shorthand = rest[1:2]
			rest = strings.TrimSpace(rest[3:])
		}

		longPart, metavar, _ := strings.Cut(rest, " ")
		longName := strings.TrimPrefix(longPart, "--")

		rows = append(rows, parsedFlagRow{
			shorthand: shorthand,
			longName:  longName,
			metavar:   strings.TrimSpace(metavar),
		})
	}

	return rows
}

func parseCommandSectionNames(lines []string) []string {
	var names []string

	for _, line := range lines {
		if len(line) < 3 || line[0] != ' ' || line[1] != ' ' || line[2] == ' ' {
			continue
		}

		trimmed := strings.TrimSpace(line)
		first, _, _ := strings.Cut(trimmed, " ")
		name := strings.TrimSuffix(first, ",")

		if name != "" {
			names = append(names, name)
		}
	}

	return names
}
