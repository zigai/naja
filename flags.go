package naja

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja/logview"
)

const (
	maxInlineChoicesCount = 4
	maxInlineChoicesWidth = 32
)

var (
	errInvalidEnumValue  = errors.New("invalid value")
	errIntOutOfRange     = errors.New("integer out of range")
	errNonPositiveDur    = errors.New("duration must be greater than zero")
	errNilFlagValueBound = errors.New("flag target is nil")
)

// EnumValue implements pflag.Value for a fixed set of case-insensitive choices with optional aliases.
type EnumValue struct {
	target  *string
	allowed []string
	aliases map[string]string
	typeStr string
}

// BoundedIntValue implements pflag.Value for an integer restricted to [minVal, maxVal].
type BoundedIntValue struct {
	target  *int
	minVal  int
	maxVal  int
	typeStr string
}

// PositiveDurationValue implements pflag.Value for a strictly positive Go duration (> 0).
type PositiveDurationValue struct {
	target *time.Duration
}

// HumanDurationValue implements pflag.Value for a strictly positive human duration supporting
// compound units such as "15m", "2h", "1d", "1w", or "1w2d3h".
type HumanDurationValue struct {
	target *time.Duration
}

// NewEnumValue returns a pflag.Value validating against allowed choices and optional case-insensitive aliases.
func NewEnumValue(target *string, allowed []string, aliases map[string]string) *EnumValue {
	normAliases := make(map[string]string, len(aliases))
	for k, v := range aliases {
		normAliases[strings.ToLower(strings.TrimSpace(k))] = v
	}

	return &EnumValue{
		target:  target,
		allowed: slices.Clone(allowed),
		aliases: normAliases,
		typeStr: "choice",
	}
}

// String returns the current enum value.
func (e *EnumValue) String() string {
	if e == nil || e.target == nil {
		return ""
	}

	return *e.target
}

// Set validates and assigns raw against the configured allowed choices and aliases.
func (e *EnumValue) Set(raw string) error {
	if e == nil || e.target == nil {
		return errNilFlagValueBound
	}

	lower := strings.ToLower(strings.TrimSpace(raw))
	if mapped, ok := e.aliases[lower]; ok {
		lower = strings.ToLower(mapped)
	}

	for _, choice := range e.allowed {
		if strings.ToLower(choice) == lower {
			*e.target = choice
			return nil
		}
	}

	return fmt.Errorf(
		"%w %q: expected one of %s",
		errInvalidEnumValue,
		raw,
		strings.Join(e.allowed, ", "),
	)
}

// Type returns the pflag type name used for metavar inference.
func (e *EnumValue) Type() string {
	if e == nil || e.typeStr == "" {
		return "choice"
	}

	return e.typeStr
}

// NewBoundedIntValue returns a pflag.Value accepting integers in [minVal, maxVal].
func NewBoundedIntValue(target *int, minVal int, maxVal int) *BoundedIntValue {
	return &BoundedIntValue{
		target:  target,
		minVal:  minVal,
		maxVal:  maxVal,
		typeStr: "count",
	}
}

// String returns the current integer value formatted in base 10.
func (b *BoundedIntValue) String() string {
	if b == nil || b.target == nil {
		return "0"
	}

	return strconv.Itoa(*b.target)
}

// Set parses raw as an integer and enforces [minVal, maxVal].
func (b *BoundedIntValue) Set(raw string) error {
	if b == nil || b.target == nil {
		return errNilFlagValueBound
	}

	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf(
			"%w: expected an integer from %d to %d",
			errIntOutOfRange,
			b.minVal,
			b.maxVal,
		)
	}

	if n < b.minVal || n > b.maxVal {
		return fmt.Errorf(
			"%w: expected an integer from %d to %d",
			errIntOutOfRange,
			b.minVal,
			b.maxVal,
		)
	}

	*b.target = n

	return nil
}

// Type returns the pflag type name used for metavar inference.
func (b *BoundedIntValue) Type() string {
	if b == nil || b.typeStr == "" {
		return "count"
	}

	return b.typeStr
}

// NewPositiveDurationValue returns a pflag.Value accepting durations strictly greater than zero.
func NewPositiveDurationValue(target *time.Duration) *PositiveDurationValue {
	return &PositiveDurationValue{target: target}
}

// String returns the current duration value.
func (d *PositiveDurationValue) String() string {
	if d == nil || d.target == nil {
		return "0s"
	}

	return d.target.String()
}

// Set parses raw using [time.ParseDuration] and rejects durations <= 0.
func (d *PositiveDurationValue) Set(raw string) error {
	if d == nil || d.target == nil {
		return errNilFlagValueBound
	}

	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}

	if parsed <= 0 {
		return fmt.Errorf("%w: got %q", errNonPositiveDur, raw)
	}

	*d.target = parsed

	return nil
}

// Type returns "duration" for metavar inference.
func (d *PositiveDurationValue) Type() string {
	return "duration"
}

// NewHumanDurationValue returns a pflag.Value delegating to [logview.ParseHumanDuration].
func NewHumanDurationValue(target *time.Duration) *HumanDurationValue {
	return &HumanDurationValue{target: target}
}

// String returns the current duration value.
func (d *HumanDurationValue) String() string {
	if d == nil || d.target == nil {
		return "0s"
	}

	return d.target.String()
}

// Set parses raw using [logview.ParseHumanDuration].
func (d *HumanDurationValue) Set(raw string) error {
	if d == nil || d.target == nil {
		return errNilFlagValueBound
	}

	parsed, err := logview.ParseHumanDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}

	*d.target = parsed

	return nil
}

// Type returns "duration" for metavar inference.
func (d *HumanDurationValue) Type() string {
	return "duration"
}

// EnumFlag binds a choice-validated local flag with metavar and shell completions.
func EnumFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	allowed []string,
	aliases map[string]string,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindEnumFlag(cmd, cmd.Flags(), target, name, shorthand, defVal, allowed, aliases, usage)
}

// PersistentEnumFlag binds a choice-validated persistent flag with metavar and shell completions.
func PersistentEnumFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	allowed []string,
	aliases map[string]string,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindEnumFlag(
		cmd,
		cmd.PersistentFlags(),
		target,
		name,
		shorthand,
		defVal,
		allowed,
		aliases,
		usage,
	)
}

func bindEnumFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *string,
	name string,
	shorthand string,
	defVal string,
	allowed []string,
	aliases map[string]string,
	usage string,
) *pflag.Flag {
	if target != nil {
		*target = defVal
	}

	flag := fs.VarPF(NewEnumValue(target, allowed, aliases), name, shorthand, usage)
	flag.DefValue = defVal

	mv := "<choice>"

	if len(allowed) >= 1 && len(allowed) <= maxInlineChoicesCount {
		joined := "<" + strings.Join(allowed, "|") + ">"
		if len(joined) <= maxInlineChoicesWidth {
			mv = joined
		}
	}

	SetMetavar(flag, mv)

	if len(allowed) > 0 {
		SetFlagChoices(cmd, name, allowed...)
	} else {
		_ = cmd.RegisterFlagCompletionFunc(name, cobra.NoFileCompletions)
	}

	return flag
}

// FormatFlag registers a long-only local --format flag defaulting allowed to ["table", "json", "yaml"]
// and usage to "Output format" when empty.
func FormatFlag(
	cmd *cobra.Command,
	target *string,
	defVal string,
	allowed []string,
	usage string,
) *pflag.Flag {
	if len(allowed) == 0 {
		allowed = []string{"table", "json", "yaml"}
	}

	if usage == "" {
		usage = "Output format"
	}

	return EnumFlag(cmd, target, "format", "", defVal, allowed, nil, usage)
}

// PersistentFormatFlag registers a long-only persistent --format flag.
func PersistentFormatFlag(
	cmd *cobra.Command,
	target *string,
	defVal string,
	allowed []string,
	usage string,
) *pflag.Flag {
	if len(allowed) == 0 {
		allowed = []string{"table", "json", "yaml"}
	}

	if usage == "" {
		usage = "Output format"
	}

	return PersistentEnumFlag(cmd, target, "format", "", defVal, allowed, nil, usage)
}

// BoundedIntFlag binds a local integer flag enforced in [minVal, maxVal], allowing defVal == 0
// when minVal > 0 at registration time to represent an unset optional flag.
func BoundedIntFlag(
	cmd *cobra.Command,
	target *int,
	name string,
	shorthand string,
	defVal int,
	minVal int,
	maxVal int,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindBoundedIntFlag(
		cmd,
		cmd.Flags(),
		target,
		name,
		shorthand,
		defVal,
		minVal,
		maxVal,
		usage,
	)
}

// PersistentBoundedIntFlag binds a persistent integer flag enforced in [minVal, maxVal].
func PersistentBoundedIntFlag(
	cmd *cobra.Command,
	target *int,
	name string,
	shorthand string,
	defVal int,
	minVal int,
	maxVal int,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindBoundedIntFlag(
		cmd,
		cmd.PersistentFlags(),
		target,
		name,
		shorthand,
		defVal,
		minVal,
		maxVal,
		usage,
	)
}

func bindBoundedIntFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *int,
	name string,
	shorthand string,
	defVal int,
	minVal int,
	maxVal int,
	usage string,
) *pflag.Flag {
	if target != nil {
		*target = defVal
	}

	flag := fs.VarPF(NewBoundedIntValue(target, minVal, maxVal), name, shorthand, usage)
	flag.DefValue = strconv.Itoa(defVal)
	SetMetavar(flag, fmt.Sprintf("<%d-%d>", minVal, maxVal))

	_ = cmd.RegisterFlagCompletionFunc(name, cobra.NoFileCompletions)

	return flag
}

// PositiveDurationFlag binds a strictly positive local Go duration flag with <duration> metavar
// and file completion disabled.
func PositiveDurationFlag(
	cmd *cobra.Command,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindPositiveDurationFlag(cmd, cmd.Flags(), target, name, shorthand, defVal, usage)
}

// PersistentPositiveDurationFlag binds a strictly positive persistent Go duration flag.
func PersistentPositiveDurationFlag(
	cmd *cobra.Command,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindPositiveDurationFlag(
		cmd,
		cmd.PersistentFlags(),
		target,
		name,
		shorthand,
		defVal,
		usage,
	)
}

func bindPositiveDurationFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if target != nil {
		*target = defVal
	}

	flag := fs.VarPF(NewPositiveDurationValue(target), name, shorthand, usage)
	flag.DefValue = defVal.String()
	SetMetavar(flag, "<duration>")

	_ = cmd.RegisterFlagCompletionFunc(name, cobra.NoFileCompletions)

	return flag
}

// HumanDurationFlag binds a strictly positive local human-friendly duration flag (ns/us/ms/s/m/h/d/w)
// with <duration> metavar and file completion disabled.
func HumanDurationFlag(
	cmd *cobra.Command,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindHumanDurationFlag(cmd, cmd.Flags(), target, name, shorthand, defVal, usage)
}

// PersistentHumanDurationFlag binds a strictly positive persistent human-friendly duration flag.
func PersistentHumanDurationFlag(
	cmd *cobra.Command,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindHumanDurationFlag(
		cmd,
		cmd.PersistentFlags(),
		target,
		name,
		shorthand,
		defVal,
		usage,
	)
}

func bindHumanDurationFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *time.Duration,
	name string,
	shorthand string,
	defVal time.Duration,
	usage string,
) *pflag.Flag {
	if target != nil {
		*target = defVal
	}

	flag := fs.VarPF(NewHumanDurationValue(target), name, shorthand, usage)
	flag.DefValue = defVal.String()
	SetMetavar(flag, "<duration>")

	_ = cmd.RegisterFlagCompletionFunc(name, cobra.NoFileCompletions)

	return flag
}

// PathFlag binds a local file-path string flag with <path> metavar and filename shell completion.
func PathFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
	exts ...string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindPathFlag(cmd, cmd.Flags(), target, name, shorthand, defVal, usage, false, exts...)
}

// PersistentPathFlag binds a persistent file-path string flag with <path> metavar and filename completion.
func PersistentPathFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
	exts ...string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindPathFlag(
		cmd,
		cmd.PersistentFlags(),
		target,
		name,
		shorthand,
		defVal,
		usage,
		true,
		exts...,
	)
}

func bindPathFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
	persistent bool,
	exts ...string,
) *pflag.Flag {
	if target != nil {
		fs.StringVarP(target, name, shorthand, defVal, usage)
	} else {
		fs.StringP(name, shorthand, defVal, usage)
	}

	flag := fs.Lookup(name)
	SetMetavar(flag, "<path>")

	if persistent {
		_ = cmd.MarkPersistentFlagFilename(name, exts...)
	} else {
		_ = cmd.MarkFlagFilename(name, exts...)
	}

	return flag
}

// DirFlag binds a local directory-path string flag with <dir> metavar and dirname shell completion.
func DirFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindDirFlag(cmd, cmd.Flags(), target, name, shorthand, defVal, usage, false)
}

// PersistentDirFlag binds a persistent directory-path string flag with <dir> metavar and dirname completion.
func PersistentDirFlag(
	cmd *cobra.Command,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	return bindDirFlag(cmd, cmd.PersistentFlags(), target, name, shorthand, defVal, usage, true)
}

func bindDirFlag(
	cmd *cobra.Command,
	fs *pflag.FlagSet,
	target *string,
	name string,
	shorthand string,
	defVal string,
	usage string,
	persistent bool,
) *pflag.Flag {
	if target != nil {
		fs.StringVarP(target, name, shorthand, defVal, usage)
	} else {
		fs.StringP(name, shorthand, defVal, usage)
	}

	flag := fs.Lookup(name)
	SetMetavar(flag, "<dir>")

	if persistent {
		_ = cmd.MarkPersistentFlagDirname(name)
	} else {
		_ = cmd.MarkFlagDirname(name)
	}

	return flag
}
