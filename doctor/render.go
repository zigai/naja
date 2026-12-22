package doctor

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/zigai/naja/term"
)

const (
	headerLabelWidth = 10
	statusWidth      = 4
	minCheckNameW    = 4
	defaultTTYWidth  = 80
	minWrapWidth     = 20
	fixIndent        = 8
	columnPadding    = 2
	wrapLinesInitCap = 2
	fixPrefix        = "fix: "
	ansiReset        = "\x1b[0m"

	escapeGrowPad  = 8
	c0Limit        = 0x20
	asciiDEL       = 0x7f
	c1Start        = 0x80
	c1End          = 0x9f
	bidiArabicMark = 0x061c
	bidiLRM        = 0x200e
	bidiRLM        = 0x200f
	bidiLRE        = 0x202a
	bidiRLO        = 0x202e
	bidiLRI        = 0x2066
	bidiPDI        = 0x2069
	maxByteRune    = 0x100
	maxBMPRune     = 0xffff
)

// RenderOptions configures doctor text output.
//
//exhaustruct:optional
type RenderOptions struct {
	Color   *bool
	TTY     *bool
	Width   int
	HomeDir string
	AppName string
	Quiet   bool
}

type jsonReport struct {
	Version    string            `json:"version"`
	Build      BuildInfo         `json:"build"`
	Install    InstallInfo       `json:"install"`
	Paths      *Paths            `json:"paths,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	EnvSecrets []string          `json:"env_secrets,omitempty"`
	Checks     []Check           `json:"checks"`
	Fixes      []FixResult       `json:"fixes,omitempty"`
	Verdict    string            `json:"verdict"`
	Summary    Summary           `json:"summary"`
}

type checkGroup struct {
	name   string
	checks []Check
}

type envEntry struct {
	name   string
	value  string
	secret bool
}

// RenderJSON renders r as a 2-space indented JSON document matching the doctor format.
func RenderJSON(w io.Writer, r Report) error {
	checks := r.Checks
	if checks == nil {
		checks = []Check{}
	}

	var paths *Paths
	if !r.Paths.isEmpty() {
		paths = r.Paths
	}

	var envSecrets []string

	secretSet := make(map[string]bool, len(r.EnvSecrets))

	if len(r.EnvSecrets) > 0 {
		envSecrets = slices.Clone(r.EnvSecrets)
		slices.Sort(envSecrets)
		envSecrets = slices.Compact(envSecrets)

		for _, s := range envSecrets {
			secretSet[s] = true
		}
	}

	var sanitizedEnv map[string]string
	if len(r.Env) > 0 {
		sanitizedEnv = make(map[string]string, len(r.Env))
		for k, v := range r.Env {
			if !secretSet[k] {
				sanitizedEnv[k] = v
			}
		}

		if len(sanitizedEnv) == 0 {
			sanitizedEnv = nil
		}
	}

	doc := jsonReport{
		Version:    r.Version,
		Build:      r.Build,
		Install:    r.Install,
		Paths:      paths,
		Env:        sanitizedEnv,
		EnvSecrets: envSecrets,
		Checks:     checks,
		Fixes:      r.Fixes,
		Verdict:    r.Verdict(),
		Summary:    r.Summary(),
	}

	if err := term.WriteJSON(w, doc); err != nil {
		return fmt.Errorf("render doctor json: %w", err)
	}

	return nil
}

// RenderText renders r as a human-readable diagnostic report with optional 16-color status words
// and TTY-only hanging-indent wrapping.
func RenderText(w io.Writer, r Report, opts RenderOptions) error {
	colorOn := resolveBool(opts.Color, func() bool { return term.ColorEnabled(w) })
	isTTY := resolveBool(opts.TTY, func() bool { return term.IsTerminal(w) })

	wrapWidth := 0
	if isTTY {
		wrapWidth = opts.Width
		if wrapWidth <= 0 {
			wrapWidth = term.Width(w, defaultTTYWidth)
		}
	}

	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	appName := opts.AppName
	if appName == "" {
		appName = r.Name
	}

	var b strings.Builder

	writeHeader(&b, r, homeDir)
	writeChecks(&b, filterChecks(r.Checks, opts.Quiet), colorOn, wrapWidth, homeDir, appName)
	writeSummary(&b, r)

	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("render doctor text: %w", err)
	}

	return nil
}

// WriteFixHint writes a stderr hint when r contains automatic fixes.
func WriteFixHint(w io.Writer, r Report, appName string) error {
	count := r.AutoFixCount()
	if count == 0 {
		return nil
	}

	if appName == "" {
		appName = r.Name
	}

	if appName == "" {
		appName = "app"
	}

	if _, err := fmt.Fprintf(
		w,
		"Run '%s doctor --fix' to apply %s.\n",
		escapeTerminal(appName),
		pluralize(count, "fix", "fixes"),
	); err != nil {
		return fmt.Errorf("write doctor fix hint: %w", err)
	}

	return nil
}

func filterChecks(checks []Check, quiet bool) []Check {
	if !quiet {
		return checks
	}

	filtered := make([]Check, 0, len(checks))
	for _, c := range checks {
		if c.Status == StatusOK || c.Status == StatusInfo {
			continue
		}

		filtered = append(filtered, c)
	}

	return filtered
}

func resolveBool(override *bool, detect func() bool) bool {
	if override != nil {
		return *override
	}

	return detect()
}

func writeHeader(b *strings.Builder, r Report, homeDir string) {
	writeIdentityLine(b, r)

	labelWidth := headerLabelWidth

	if r.Paths != nil {
		for _, extra := range r.Paths.Extra {
			if extra.Path == "" {
				continue
			}

			if w := ansi.StringWidth(escapeTerminal(extra.Name)); w > labelWidth {
				labelWidth = w
			}
		}
	}

	if r.Install.Executable != "" {
		val := escapeTerminal(abbreviatePath(r.Install.Executable, homeDir))
		if r.Install.Method != "" {
			val = fmt.Sprintf("%s (%s)", val, escapeTerminal(r.Install.Method))
		}

		writeMetaRowWidth(b, labelWidth, "executable", val)
	}

	if r.Paths != nil {
		writePathsMeta(b, labelWidth, r.Paths, homeDir)
	}

	writeEnvMeta(b, labelWidth, r.Env, r.EnvSecrets, homeDir)
}

func writeIdentityLine(b *strings.Builder, r Report) {
	var parts []string
	if r.Name != "" {
		parts = append(parts, escapeTerminal(r.Name))
	}

	if r.Version != "" {
		parts = append(parts, escapeTerminal(r.Version))
	}

	var buildMeta []string
	if r.Build.Commit != "" {
		buildMeta = append(buildMeta, escapeTerminal(r.Build.Commit))
	}

	if r.Build.Date != "" {
		buildMeta = append(buildMeta, escapeTerminal(r.Build.Date))
	}

	if len(buildMeta) > 0 {
		parts = append(parts, "("+strings.Join(buildMeta, ", ")+")")
	}

	if r.Build.Target != "" {
		parts = append(parts, escapeTerminal(r.Build.Target))
	}

	if len(parts) > 0 {
		b.WriteString(strings.Join(parts, " "))
		b.WriteByte('\n')
	}
}

func writePathsMeta(b *strings.Builder, labelWidth int, paths *Paths, homeDir string) {
	for i, cfg := range paths.Config {
		label := ""
		if i == 0 {
			label = "config"
		}

		writeMetaRowWidth(b, labelWidth, label, formatConfigPath(cfg, homeDir))
	}

	if paths.Data != "" {
		writeMetaRowWidth(
			b,
			labelWidth,
			"data",
			formatDirMeta(paths.Data, paths.DataSource, homeDir),
		)
	}

	if paths.Cache != "" {
		writeMetaRowWidth(
			b,
			labelWidth,
			"cache",
			formatDirMeta(paths.Cache, paths.CacheSource, homeDir),
		)
	}

	if paths.State != "" {
		writeMetaRowWidth(
			b,
			labelWidth,
			"state",
			formatDirMeta(paths.State, paths.StateSource, homeDir),
		)
	}

	if paths.Log != "" {
		writeMetaRowWidth(b, labelWidth, "log", formatDirMeta(paths.Log, paths.LogSource, homeDir))
	}

	for _, extra := range paths.Extra {
		if extra.Path == "" {
			continue
		}

		name := escapeTerminal(extra.Name)
		if name == "" {
			name = "path"
		}

		writeMetaRowWidth(b, labelWidth, name, formatDirMeta(extra.Path, extra.Source, homeDir))
	}
}

func formatConfigPath(cfg ConfigPath, homeDir string) string {
	path := escapeTerminal(abbreviatePath(cfg.Path, homeDir))

	statusText := escapeTerminal(string(cfg.Status))
	if cfg.Status == ConfigNotFound {
		statusText = "not found"
	}

	if cfg.Source == "" {
		return fmt.Sprintf("%s (%s)", path, statusText)
	}

	source := escapeTerminal(cfg.Source)
	if cfg.Status == ConfigSkipped {
		return fmt.Sprintf("%s (%s (%s))", path, statusText, source)
	}

	return fmt.Sprintf("%s (%s, via %s)", path, statusText, source)
}

func formatDirMeta(path string, source string, homeDir string) string {
	display := escapeTerminal(abbreviatePath(path, homeDir))
	if source == "" {
		return display
	}

	return fmt.Sprintf("%s (via %s)", display, escapeTerminal(source))
}

func writeEnvMeta(
	b *strings.Builder,
	labelWidth int,
	env map[string]string,
	secrets []string,
	homeDir string,
) {
	secretSet := make(map[string]bool, len(secrets))
	entries := make([]envEntry, 0, len(env)+len(secrets))

	for _, s := range secrets {
		if secretSet[s] {
			continue
		}

		secretSet[s] = true
		entries = append(entries, envEntry{name: s, value: "", secret: true})
	}

	for k, v := range env {
		if secretSet[k] {
			continue
		}

		entries = append(entries, envEntry{name: k, value: v, secret: false})
	}

	if len(entries) == 0 {
		return
	}

	slices.SortFunc(entries, func(a envEntry, c envEntry) int {
		return strings.Compare(a.name, c.name)
	})

	for i, entry := range entries {
		label := ""
		if i == 0 {
			label = "env"
		}

		safeName := escapeTerminal(entry.name)
		if entry.secret {
			writeMetaRowWidth(b, labelWidth, label, safeName+" (set)")
			continue
		}

		writeMetaRowWidth(
			b,
			labelWidth,
			label,
			safeName+"="+escapeTerminal(abbreviatePath(entry.value, homeDir)),
		)
	}
}

func writeMetaRowWidth(b *strings.Builder, labelWidth int, label string, value string) {
	fmt.Fprintf(b, "  %-*s  %s\n", labelWidth, label, value)
}

func writeChecks(
	b *strings.Builder,
	checks []Check,
	colorOn bool,
	wrapWidth int,
	homeDir string,
	appName string,
) {
	if len(checks) == 0 {
		return
	}

	groups := groupChecks(checks)
	nameW := maxCheckNameWidth(checks)
	msgCol := columnPadding + statusWidth + columnPadding + nameW + columnPadding

	for _, grp := range groups {
		b.WriteByte('\n')
		b.WriteString(grp.name)
		b.WriteByte('\n')

		for _, c := range grp.checks {
			shortName := escapeTerminal(checkShortName(c))
			statusCell := formatStatus(c.Status, colorOn)
			pad := strings.Repeat(" ", nameW-ansi.StringWidth(shortName)+columnPadding)

			rawMsg := c.Message
			if rawMsg == "" && c.Needs != "" {
				rawMsg = "needs " + c.Needs
			}

			msg := escapeTerminal(abbreviatePathsInText(rawMsg, homeDir))

			prefix := fmt.Sprintf("  %s  %s%s", statusCell, shortName, pad)
			writeWrappedLine(b, prefix, msg, msgCol, wrapWidth)

			detailPrefix := strings.Repeat(" ", msgCol)

			for _, detail := range c.Details {
				detailText := escapeTerminal(abbreviatePathsInText(detail, homeDir))
				writeWrappedLine(b, detailPrefix, detailText, msgCol, wrapWidth)
			}

			if c.Fix != nil {
				fixText := formatFixText(c.Fix, appName, homeDir)
				if fixText != "" {
					lead := strings.Repeat(" ", fixIndent) + fixPrefix
					fixCol := fixIndent + len(fixPrefix)
					writeWrappedLine(b, lead, fixText, fixCol, wrapWidth)
				}
			}
		}
	}
}

func groupChecks(checks []Check) []checkGroup {
	var groups []checkGroup

	index := make(map[string]int)

	for _, c := range checks {
		name := escapeTerminal(c.Group)
		if name == "" {
			name = "Checks"
		}

		idx, ok := index[name]
		if !ok {
			idx = len(groups)
			index[name] = idx
			groups = append(groups, checkGroup{name: name, checks: nil})
		}

		groups[idx].checks = append(groups[idx].checks, c)
	}

	return groups
}

func maxCheckNameWidth(checks []Check) int {
	maxW := minCheckNameW
	for _, c := range checks {
		if w := ansi.StringWidth(escapeTerminal(checkShortName(c))); w > maxW {
			maxW = w
		}
	}

	return maxW
}

func checkShortName(c Check) string {
	prefix := strings.ToLower(c.Group) + "."
	if c.Group != "" && strings.HasPrefix(c.ID, prefix) {
		return strings.TrimPrefix(c.ID, prefix)
	}

	if _, after, ok := strings.Cut(c.ID, "."); ok && after != "" {
		return after
	}

	return c.ID
}

func formatStatus(status Status, colorOn bool) string {
	word := escapeTerminal(string(status))
	pad := strings.Repeat(" ", max(statusWidth-len(word), 0))

	if !colorOn {
		return word + pad
	}

	code := statusANSICode(status)
	if code == "" {
		return word + pad
	}

	return code + word + ansiReset + pad
}

func statusANSICode(status Status) string {
	switch status {
	case StatusOK:
		return "\x1b[32m"
	case StatusInfo:
		return "\x1b[94m"
	case StatusWarn:
		return "\x1b[33m"
	case StatusFail:
		return "\x1b[31m"
	case StatusSkip:
		return "\x1b[90m"
	default:
		return ""
	}
}

func formatFixText(fix *Fix, appName string, homeDir string) string {
	text := fix.Command
	if text == "" {
		text = fix.Manual
	}

	if text == "" {
		return ""
	}

	text = escapeTerminal(abbreviatePathsInText(text, homeDir))

	if fix.Automatic && appName != "" {
		autoCmd := escapeTerminal(appName) + " doctor --fix"
		if text != autoCmd && !strings.Contains(text, autoCmd) {
			text = fmt.Sprintf("%s (or: %s)", text, autoCmd)
		}
	}

	return text
}

func writeWrappedLine(
	b *strings.Builder,
	prefix string,
	text string,
	hangCol int,
	wrapWidth int,
) {
	if wrapWidth <= 0 {
		b.WriteString(prefix)
		b.WriteString(text)
		b.WriteByte('\n')

		return
	}

	avail := max(wrapWidth-hangCol, minWrapWidth)
	lines := wrapWords(text, avail)
	indent := strings.Repeat(" ", hangCol)

	b.WriteString(prefix)
	b.WriteString(lines[0])
	b.WriteByte('\n')

	for _, cont := range lines[1:] {
		b.WriteString(indent)
		b.WriteString(cont)
		b.WriteByte('\n')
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

	curW := 0

	for _, word := range words {
		w := ansi.StringWidth(word)
		if curW == 0 {
			cur.WriteString(word)

			curW = w

			continue
		}

		if curW+1+w <= maxWidth {
			cur.WriteByte(' ')
			cur.WriteString(word)

			curW += 1 + w

			continue
		}

		lines = append(lines, cur.String())
		cur.Reset()
		cur.WriteString(word)

		curW = w
	}

	if cur.Len() > 0 {
		lines = append(lines, cur.String())
	}

	return lines
}

func writeSummary(b *strings.Builder, r Report) {
	s := r.Summary()
	fmt.Fprintf(
		b,
		"\n%s\n%d ok, %d info, %d warn, %d fail, %d skip\n",
		r.Verdict(),
		s.OK,
		s.Info,
		s.Warn,
		s.Fail,
		s.Skip,
	)
}

func abbreviatePath(path string, homeDir string) string {
	if homeDir == "" || path == "" {
		return path
	}

	cleanHome := filepath.Clean(homeDir)
	if cleanHome == "/" || cleanHome == "." {
		return path
	}

	if path == cleanHome {
		return "~"
	}

	prefix := cleanHome + string(os.PathSeparator)
	if after, ok := strings.CutPrefix(path, prefix); ok {
		return "~" + string(os.PathSeparator) + after
	}

	return path
}

func abbreviatePathsInText(text string, homeDir string) string {
	if homeDir == "" || text == "" {
		return text
	}

	cleanHome := filepath.Clean(homeDir)
	if cleanHome == "/" || cleanHome == "." {
		return text
	}

	prefix := cleanHome + string(os.PathSeparator)
	if !strings.Contains(text, prefix) {
		return text
	}

	return strings.ReplaceAll(text, prefix, "~"+string(os.PathSeparator))
}

func escapeTerminal(s string) string {
	if !containsHostileRune(s) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + escapeGrowPad)

	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			b.WriteByte(s[i])
			i++

			continue
		}

		if !isHostileRune(r) {
			b.WriteString(s[i : i+width])
			i += width

			continue
		}

		writeEscapedRune(&b, r)

		i += width
	}

	return b.String()
}

func containsHostileRune(s string) bool {
	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		i += width

		if r == utf8.RuneError && width == 1 {
			continue
		}

		if isHostileRune(r) {
			return true
		}
	}

	return false
}

func writeEscapedRune(b *strings.Builder, r rune) {
	switch r {
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	case '\a':
		b.WriteString(`\a`)
	case '\b':
		b.WriteString(`\b`)
	case '\f':
		b.WriteString(`\f`)
	case '\v':
		b.WriteString(`\v`)
	default:
		switch {
		case r < maxByteRune:
			fmt.Fprintf(b, `\x%02x`, r)
		case r <= maxBMPRune:
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			fmt.Fprintf(b, `\U%08x`, r)
		}
	}
}

func isHostileRune(r rune) bool {
	if r < c0Limit || r == asciiDEL {
		return true
	}

	if r >= c1Start && r <= c1End {
		return true
	}

	switch {
	case r == bidiArabicMark, r == bidiLRM, r == bidiRLM:
		return true
	case r >= bidiLRE && r <= bidiRLO:
		return true
	case r >= bidiLRI && r <= bidiPDI:
		return true
	}

	return false
}
