package strata

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/strata"
	stratacobra "github.com/zigai/strata/bridge/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/table"
	"github.com/zigai/naja/term"
)

const (
	skipSelfLoadAnnotation   = "github.com/zigai/strata/skip-self-load"
	requireLoadAnnotation    = "github.com/zigai/naja/strata/require-load"
	valueShrinkPriority      = 2
	sourceShrinkPriority     = 1
	emptyShowTableMessage    = "No configuration settings."
	configEditTempPattern    = "naja-strata-edit-*"
	unknownConfigKeySingular = "1 unknown key in configuration"
)

var (
	errNilBinding      = errors.New("naja/strata: binding is nil")
	errMissingEditFile = errors.New("configuration file does not exist")
)

// Binding wraps a [stratacobra.Binding] with naja CLI contract defaults,
// table-formatted `config show`, and interactive `config edit`.
type Binding[T any] struct {
	inner *stratacobra.Binding[T]
}

type showJSONHistoryEntry struct {
	Value    string `json:"value"`
	Source   string `json:"source"`
	Location string `json:"location"`
}

type showJSONSetting struct {
	Key      string                 `json:"key"`
	Value    string                 `json:"value"`
	Source   string                 `json:"source"`
	Location string                 `json:"location"`
	History  []showJSONHistoryEntry `json:"history,omitempty"`
}

type showJSONUnknownKey struct {
	Key        string `json:"key"`
	Source     string `json:"source,omitempty"`
	Path       string `json:"path,omitempty"`
	Line       int    `json:"line,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

type showJSONOutput struct {
	Settings    []showJSONSetting    `json:"settings"`
	UnknownKeys []showJSONUnknownKey `json:"unknown_keys,omitempty"`
}

// Bind installs strata configuration loading on root and wraps the resulting
// Cobra binding with naja metadata and command integrations.
func Bind[T any](root *cobra.Command, cfg *T, opts ...strata.Option) *Binding[T] {
	return Wrap(stratacobra.Bind(root, cfg, opts...))
}

// Wrap adapts an existing [stratacobra.Binding] to naja conventions, setting
// the `<path>` metavar and `[env: ...]` annotation on `--config`, auto-skipping
// bare groups, `doctor`, and `logs`, and mapping flag conflict errors to exit 2.
func Wrap[T any](inner *stratacobra.Binding[T]) *Binding[T] {
	if inner == nil {
		panic("naja/strata.Wrap requires a non-nil binding")
	}

	if root := inner.Root(); root != nil {
		cfgFlag := root.PersistentFlags().Lookup("config")
		naja.SetMetavar(cfgFlag, "<path>")

		if envVar := inner.ConfigEnvVar(); envVar != "" {
			naja.SetFlagEnv(cfgFlag, envVar)
		}

		if prevPreRunE := root.PersistentPreRunE; prevPreRunE != nil {
			root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
				if isGroupCommand(cmd) || isDiagnosticCommand(cmd) {
					return nil
				}

				err := prevPreRunE(cmd, args)
				if err == nil {
					return nil
				}

				if errors.Is(err, stratacobra.ErrConflictingConfigFlags) {
					return &naja.UsageError{
						Code: naja.CodeInvalidArgument,
						Err:  err,
					}
				}

				return err
			}
		}
	}

	return &Binding[T]{inner: inner}
}

func isDiagnosticCommand(cmd *cobra.Command) bool {
	for cur := cmd; cur != nil; cur = cur.Parent() {
		if cur.Annotations[requireLoadAnnotation] == "true" {
			return false
		}
	}

	for cur := cmd; cur != nil; cur = cur.Parent() {
		parent := cur.Parent()
		if parent == nil || parent.HasParent() {
			continue
		}

		if cur.Name() == "doctor" || cur.Name() == "logs" {
			return true
		}
	}

	return false
}

func isGroupCommand(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}

	if cmd.Annotations["naja.require_subcommand"] == "true" {
		return true
	}

	if cmd.RunE != nil &&
		reflect.ValueOf(cmd.RunE).Pointer() == reflect.ValueOf(naja.RequireSubcommand).Pointer() {
		return true
	}

	return !cmd.Runnable() && cmd.HasAvailableSubCommands()
}

// SkipLoad marks commands whose execution must bypass configuration loading.
func SkipLoad(cmds ...*cobra.Command) {
	stratacobra.SkipLoad(cmds...)
}

// RequireLoad opts diagnostic commands (such as `logs server`) back into
// automatic configuration loading instead of being auto-skipped by name.
func RequireLoad(cmds ...*cobra.Command) {
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}

		if cmd.Annotations == nil {
			cmd.Annotations = make(map[string]string)
		}

		cmd.Annotations[requireLoadAnnotation] = "true"
	}
}

// Inner returns the underlying [stratacobra.Binding].
func (b *Binding[T]) Inner() *stratacobra.Binding[T] {
	if b == nil {
		return nil
	}

	return b.inner
}

// NoConfig reports whether --no-config was set for the current command.
func (b *Binding[T]) NoConfig() bool {
	if b == nil || b.inner == nil {
		return false
	}

	return b.inner.NoConfig()
}

// ConfigPath returns the explicit --config path, if one was set.
func (b *Binding[T]) ConfigPath() string {
	if b == nil || b.inner == nil {
		return ""
	}

	return b.inner.ConfigPath()
}

// ConfigEnvVar returns the environment variable name overriding the config file path.
func (b *Binding[T]) ConfigEnvVar() string {
	if b == nil || b.inner == nil {
		return ""
	}

	return b.inner.ConfigEnvVar()
}

// Flag binds a flag for key on flagSet using the bound struct field's type and defaults.
func (b *Binding[T]) Flag(flagSet *pflag.FlagSet, key string, usage string) *pflag.Flag {
	if b == nil || b.inner == nil {
		panic(errNilBinding)
	}

	return b.inner.Flag(flagSet, key, usage)
}

// FlagP is [Binding.Flag] with a shorthand flag name.
func (b *Binding[T]) FlagP(
	flagSet *pflag.FlagSet,
	key string,
	shorthand string,
	usage string,
) *pflag.Flag {
	if b == nil || b.inner == nil {
		panic(errNilBinding)
	}

	return b.inner.FlagP(flagSet, key, shorthand, usage)
}

// Load merges defaults, files, environment, and changed flags into the bound struct.
func (b *Binding[T]) Load(cmd *cobra.Command) error {
	if b == nil || b.inner == nil {
		return errNilBinding
	}

	if err := b.inner.Load(cmd); err != nil {
		if errors.Is(err, stratacobra.ErrConflictingConfigFlags) {
			return &naja.UsageError{
				Code: naja.CodeInvalidArgument,
				Err:  err,
			}
		}

		return fmt.Errorf("load configuration: %w", err)
	}

	return nil
}

// Metadata returns provenance from the latest successful load, or nil before the first load.
func (b *Binding[T]) Metadata() *strata.Metadata {
	if b == nil || b.inner == nil {
		return nil
	}

	return b.inner.Metadata()
}

// EditPath returns the file targeted by configuration edits.
func (b *Binding[T]) EditPath() (string, error) {
	if b == nil || b.inner == nil {
		return "", errNilBinding
	}

	path, err := b.inner.EditPath()
	if err != nil {
		return "", fmt.Errorf("resolve edit path: %w", err)
	}

	return path, nil
}

// Set validates key and value against T and updates the file at EditPath.
func (b *Binding[T]) Set(key string, value any) (string, error) {
	if b == nil || b.inner == nil {
		return "", errNilBinding
	}

	path, err := b.inner.Set(key, value)
	if err != nil {
		return "", fmt.Errorf("set configuration key: %w", err)
	}

	return path, nil
}

// Unset validates key against T and removes it from the file at EditPath.
func (b *Binding[T]) Unset(key string) (string, error) {
	if b == nil || b.inner == nil {
		return "", errNilBinding
	}

	path, err := b.inner.Unset(key)
	if err != nil {
		return "", fmt.Errorf("unset configuration key: %w", err)
	}

	return path, nil
}

// Init writes a new user config template at EditPath.
func (b *Binding[T]) Init(opts ...strata.Option) (string, error) {
	if b == nil || b.inner == nil {
		return "", errNilBinding
	}

	path, err := b.inner.Init(opts...)
	if err != nil {
		return "", fmt.Errorf("initialize configuration file: %w", err)
	}

	return path, nil
}

// ConfigCommand builds `config` (`show`, `set`, `unset`, `edit`, `init`, `path`) aligned
// with naja's CLI contract, table formatting, and interactive editor support.
func (b *Binding[T]) ConfigCommand() *cobra.Command {
	if b == nil || b.inner == nil {
		panic(errNilBinding)
	}

	config := &cobra.Command{
		Use:         "config",
		Short:       "Show and edit the configuration",
		Args:        naja.NoArgs,
		Annotations: map[string]string{skipSelfLoadAnnotation: "true"},
	}
	naja.MarkGroup(config)

	innerCfg := b.inner.ConfigCommand()
	setCmd := detachSubcommand(innerCfg, "set")
	unsetCmd := detachSubcommand(innerCfg, "unset")
	initCmd := detachSubcommand(innerCfg, "init")
	pathCmd := detachSubcommand(innerCfg, "path")

	if setCmd != nil {
		setCmd.Short = capitalizeFirst(setCmd.Short)
		setCmd.Args = naja.ExactArgs(
			naja.Argument{Name: "<key>", Description: "Configuration key"},
			naja.Argument{Name: "<value>", Description: "Configuration value"},
		)
	}

	if unsetCmd != nil {
		unsetCmd.Short = capitalizeFirst(unsetCmd.Short)
		unsetCmd.Args = naja.ExactArgs(
			naja.Argument{Name: "<key>", Description: "Configuration key"},
		)
	}

	if initCmd != nil {
		initCmd.Short = capitalizeFirst(initCmd.Short)
		initCmd.Args = naja.NoArgs
	}

	if pathCmd != nil {
		pathCmd.Short = capitalizeFirst(pathCmd.Short)
		pathCmd.Args = naja.NoArgs
	}

	editCmd := b.configEditCommand()
	SkipLoad(editCmd)

	config.AddCommand(b.configShowCommand())

	for _, sub := range []*cobra.Command{setCmd, unsetCmd, editCmd, initCmd, pathCmd} {
		if sub != nil {
			config.AddCommand(sub)
		}
	}

	return config
}

func detachSubcommand(parent *cobra.Command, name string) *cobra.Command {
	if parent == nil {
		return nil
	}

	for _, sub := range parent.Commands() {
		if sub.Name() == name {
			parent.RemoveCommand(sub)
			return sub
		}
	}

	return nil
}

func (b *Binding[T]) configShowCommand() *cobra.Command {
	var (
		showHistory bool
		jsonOutput  bool
	)

	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show every setting and where its value came from",
		Args:  naja.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isJSONActive(cmd, jsonOutput) {
				return b.writeConfigShowJSON(cmd, showHistory)
			}

			return b.writeConfigShowTable(cmd, showHistory)
		},
	}

	cmd.Flags().BoolVar(&showHistory, "history", false, "Show overridden values from lower layers")

	if root := b.inner.Root(); root == nil || root.PersistentFlags().Lookup("json") == nil {
		cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit configuration as JSON")
	}

	return cmd
}

func (b *Binding[T]) writeConfigShowJSON(cmd *cobra.Command, showHistory bool) error {
	meta := b.Metadata()
	origins := meta.Origins()
	settings := make([]showJSONSetting, 0, len(origins))

	for _, origin := range origins {
		value := origin.RawValue
		if b.inner.IsUnsetSecret(origin.Key) {
			value = "(unset)"
		}

		entry := showJSONSetting{
			Key:      origin.Key,
			Value:    value,
			Source:   string(origin.Source),
			Location: origin.Location(),
			History:  nil,
		}

		if showHistory {
			history := meta.History(origin.Key)
			if len(history) > 1 {
				entry.History = make([]showJSONHistoryEntry, 0, len(history)-1)
				for _, prior := range slices.Backward(history[:len(history)-1]) {
					entry.History = append(entry.History, showJSONHistoryEntry{
						Value:    prior.RawValue,
						Source:   string(prior.Source),
						Location: prior.Location(),
					})
				}
			}
		}

		settings = append(settings, entry)
	}

	unknown := meta.UnknownKeys()

	var unknownEntries []showJSONUnknownKey
	if len(unknown) > 0 {
		unknownEntries = make([]showJSONUnknownKey, 0, len(unknown))
		for _, item := range unknown {
			unknownEntries = append(unknownEntries, showJSONUnknownKey{
				Key:        item.Key,
				Source:     string(item.Source),
				Path:       item.Path,
				Line:       item.Line,
				Suggestion: item.Suggestion,
			})
		}
	}

	payload := showJSONOutput{
		Settings:    settings,
		UnknownKeys: unknownEntries,
	}

	if err := term.WriteJSON(cmd.OutOrStdout(), payload); err != nil {
		return fmt.Errorf("write configuration JSON: %w", err)
	}

	return nil
}

func (b *Binding[T]) writeConfigShowTable(cmd *cobra.Command, showHistory bool) error {
	meta := b.Metadata()

	for _, unknown := range meta.UnknownKeys() {
		if _, err := fmt.Fprintf(
			cmd.ErrOrStderr(),
			"warning: %s: %s\n",
			unknown.Path,
			unknown.String(),
		); err != nil {
			return fmt.Errorf("write warning: %w", err)
		}
	}

	tbl := table.New([]table.Column{
		{Header: "KEY", Align: table.AlignLeft},
		{
			Header:         "VALUE",
			Align:          table.AlignLeft,
			Truncate:       true,
			ShrinkPriority: valueShrinkPriority,
		},
		{
			Header:         "SOURCE",
			Align:          table.AlignLeft,
			Truncate:       true,
			ShrinkPriority: sourceShrinkPriority,
		},
	}, &table.Options{
		EmptyMessage: emptyShowTableMessage,
	})

	for _, origin := range meta.Origins() {
		value := origin.RawValue
		if b.inner.IsUnsetSecret(origin.Key) {
			value = "(unset)"
		}

		tbl.AddRow(origin.Key, value, origin.Location())

		if !showHistory {
			continue
		}

		history := meta.History(origin.Key)
		if len(history) <= 1 {
			continue
		}

		for _, prior := range slices.Backward(history[:len(history)-1]) {
			tbl.AddRow("  (overrode)", prior.RawValue, prior.Location())
		}
	}

	if err := tbl.Render(cmd.OutOrStdout()); err != nil {
		return fmt.Errorf("render configuration table: %w", err)
	}

	return nil
}

func (b *Binding[T]) configEditCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "edit",
		Short: "Open the config file in an editor",
		Args:  naja.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return b.runConfigEdit(cmd)
		},
	}
}

func (b *Binding[T]) runConfigEdit(cmd *cobra.Command) error {
	path, err := b.EditPath()
	if err != nil {
		return err
	}

	resolvedPath, err := resolveEditTarget(path)
	if err != nil {
		return err
	}

	appName := resolveAppName(cmd, b.inner.Root())

	info, err := os.Stat(resolvedPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf(
				"%w: %s; create it with `%s config init`",
				errMissingEditFile,
				path,
				appName,
			)
		}

		return fmt.Errorf("stat configuration file %s: %w", path, err)
	}

	if info.IsDir() {
		return fmt.Errorf("%w: %s", strata.ErrPathIsDirectory, resolvedPath)
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", strata.ErrPathNotRegular, resolvedPath)
	}

	rawBytes, err := os.ReadFile(resolvedPath)
	if err != nil {
		return fmt.Errorf("read configuration file %s: %w", path, err)
	}

	edited, err := term.Edit(cmd.Context(), string(rawBytes), term.EditOptions{
		Stdin:      cmd.InOrStdin(),
		Stdout:     cmd.OutOrStdout(),
		Stderr:     cmd.ErrOrStderr(),
		Ext:        filepath.Ext(resolvedPath),
		NonTTYHint: fmt.Sprintf("use '%s config set' instead", appName),
	})
	if err != nil {
		if errors.Is(err, term.ErrEditUnchanged) {
			if _, writeErr := io.WriteString(
				cmd.ErrOrStderr(),
				"No changes made.\n",
			); writeErr != nil {
				return fmt.Errorf("write edit notice: %w", writeErr)
			}

			return nil
		}

		return fmt.Errorf("edit configuration: %w", err)
	}

	if err := b.validateEditedConfig(resolvedPath, edited); err != nil {
		return err
	}

	if err := term.AtomicWriteFile(resolvedPath, []byte(edited), info.Mode().Perm()); err != nil {
		return fmt.Errorf("write configuration file %s: %w", path, err)
	}

	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "updated %s\n", path); err != nil {
		return fmt.Errorf("write edit result: %w", err)
	}

	return nil
}

func (b *Binding[T]) validateEditedConfig(resolvedPath string, content string) error {
	dir := filepath.Dir(resolvedPath)
	ext := filepath.Ext(resolvedPath)

	tmp, err := os.CreateTemp(dir, "."+configEditTempPattern+ext)
	if err != nil {
		tmp, err = os.CreateTemp("", configEditTempPattern+ext)
		if err != nil {
			return fmt.Errorf("create validation temp file: %w", err)
		}
	}

	tmpPath := tmp.Name()

	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod validation temp file: %w", err)
	}

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write validation temp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close validation temp file: %w", err)
	}

	valOpts := append(
		b.inner.Options(),
		strata.WithoutFileDiscovery(),
		strata.WithAppName(""),
		strata.WithPath(tmpPath),
	)
	if _, err := strata.Load[T](valOpts...); err != nil {
		return fmt.Errorf("validate edited configuration: %w", err)
	}

	return nil
}

func resolveEditTarget(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}

		return "", fmt.Errorf("resolve configuration path %s: %w", path, err)
	}

	return resolved, nil
}

func resolveAppName(cmd *cobra.Command, root *cobra.Command) string {
	if cmd != nil && cmd.Root() != nil {
		if name := cmd.Root().DisplayName(); name != "" {
			return name
		}
	}

	if root != nil {
		if name := root.DisplayName(); name != "" {
			return name
		}
	}

	return "app"
}

func isJSONActive(cmd *cobra.Command, localJSON bool) bool {
	if localJSON {
		return true
	}

	if cmd == nil {
		return false
	}

	for _, flagSet := range []*pflag.FlagSet{cmd.Flags(), cmd.InheritedFlags()} {
		if flagSet.Lookup("json") != nil {
			if val, err := flagSet.GetBool("json"); err == nil && val {
				return true
			}
		}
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
