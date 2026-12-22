package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zigai/naja/term"
)

const (
	// StatusOK indicates the check passed.
	StatusOK Status = "ok"
	// StatusInfo reports a neutral fact from an applicable check.
	StatusInfo Status = "info"
	// StatusWarn indicates a degraded or likely-to-break condition.
	StatusWarn Status = "warn"
	// StatusFail indicates a broken core path or configured feature.
	StatusFail Status = "fail"
	// StatusSkip indicates an applicable check was not run due to a prerequisite or flag.
	StatusSkip Status = "skip"

	// ConfigLoaded indicates the config file was loaded cleanly.
	ConfigLoaded ConfigStatus = "loaded"
	// ConfigNotFound indicates no file existed at the config path.
	ConfigNotFound ConfigStatus = "not_found"
	// ConfigInvalid indicates the config file failed parsing or validation.
	ConfigInvalid ConfigStatus = "invalid"
	// ConfigUnreadable indicates the config file could not be read.
	ConfigUnreadable ConfigStatus = "unreadable"
	// ConfigSkipped indicates config loading was skipped (for example via --no-config).
	ConfigSkipped ConfigStatus = "skipped"
)

// Status classifies the outcome of an individual doctor check.
type Status string

// ConfigStatus describes the load status of a configuration file entry.
type ConfigStatus string

// BuildInfo records build provenance for the running binary.
//
//exhaustruct:optional
type BuildInfo struct {
	Commit string `json:"commit,omitempty"`
	Date   string `json:"date,omitempty"`
	Target string `json:"target,omitempty"`
}

// InstallInfo records executable location and detected installation method.
//
//exhaustruct:optional
type InstallInfo struct {
	Executable string `json:"executable,omitempty"`
	Method     string `json:"method,omitempty"`
}

// ConfigPath represents one configuration file path in precedence order.
//
//exhaustruct:optional
type ConfigPath struct {
	Path   string       `json:"path"`
	Status ConfigStatus `json:"status"`
	Source string       `json:"source,omitempty"`
}

// NamedPath represents an additional tool-specific directory or file path with optional provenance.
//
//exhaustruct:optional
type NamedPath struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Source string `json:"source,omitempty"`
}

// Paths holds applicable configuration and XDG directories resolved for the current run.
// Empty directory fields are omitted from both text and JSON output.
//
//exhaustruct:optional
type Paths struct {
	Config      []ConfigPath `json:"config,omitempty"`
	Data        string       `json:"data,omitempty"`
	Cache       string       `json:"cache,omitempty"`
	State       string       `json:"state,omitempty"`
	Log         string       `json:"log,omitempty"`
	Extra       []NamedPath  `json:"extra,omitempty"`
	DataSource  string       `json:"-"`
	CacheSource string       `json:"-"`
	StateSource string       `json:"-"`
	LogSource   string       `json:"-"`
}

// Fix describes a remediation command or manual step for a warn or fail check.
//
//exhaustruct:optional
type Fix struct {
	Manual    string `json:"manual,omitempty"`
	Command   string `json:"command,omitempty"`
	Automatic bool   `json:"automatic"`
}

// FixResult records the outcome of an automated repair executed under --fix.
type FixResult struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Result string `json:"result"`
}

// Check represents a single diagnostic check row with a stable dotted group.name ID.
//
//exhaustruct:optional
type Check struct {
	ID      string   `json:"id"`
	Group   string   `json:"group"`
	Status  Status   `json:"status"`
	Message string   `json:"message"`
	Details []string `json:"details,omitempty"`
	Needs   string   `json:"needs,omitempty"`
	Fix     *Fix     `json:"fix,omitempty"`
}

// Summary counts checks by status.
type Summary struct {
	OK   int `json:"ok"`
	Info int `json:"info"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

// Report is the single applicable diagnostic report shared by text, JSON, counts, and exit status.
//
//exhaustruct:optional
type Report struct {
	Name       string            `json:"-"`
	Version    string            `json:"version"`
	Build      BuildInfo         `json:"build"`
	Install    InstallInfo       `json:"install"`
	Paths      *Paths            `json:"paths,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	EnvSecrets []string          `json:"env_secrets,omitempty"`
	Checks     []Check           `json:"checks"`
	Fixes      []FixResult       `json:"fixes,omitempty"`
}

// Summary tallies check statuses across the report.
func (r Report) Summary() Summary {
	var s Summary

	for _, c := range r.Checks {
		switch c.Status {
		case StatusOK:
			s.OK++
		case StatusInfo:
			s.Info++
		case StatusWarn:
			s.Warn++
		case StatusFail:
			s.Fail++
		case StatusSkip:
			s.Skip++
		}
	}

	return s
}

// Verdict returns the human-readable summary sentence for the report.
func (r Report) Verdict() string {
	s := r.Summary()

	switch {
	case s.Fail == 0 && s.Warn == 0:
		return "No problems found."
	case s.Fail == 0:
		return fmt.Sprintf("No failures; %s.", pluralize(s.Warn, "warning", "warnings"))
	case s.Warn == 0:
		verb := "needs"
		if s.Fail > 1 {
			verb = "need"
		}

		return fmt.Sprintf("%s %s attention.", pluralize(s.Fail, "failure", "failures"), verb)
	default:
		return fmt.Sprintf(
			"%s and %s need attention.",
			pluralize(s.Fail, "failure", "failures"),
			pluralize(s.Warn, "warning", "warnings"),
		)
	}
}

// AutoFixCount returns the number of warn or fail checks that declare an automatic fix.
func (r Report) AutoFixCount() int {
	count := 0

	for _, c := range r.Checks {
		if (c.Status == StatusWarn || c.Status == StatusFail) && c.Fix != nil && c.Fix.Automatic {
			count++
		}
	}

	return count
}

// BuildInfoFromVersion constructs a doctor BuildInfo from term.VersionInfo and current GOOS/GOARCH.
func BuildInfoFromVersion(v term.VersionInfo) BuildInfo {
	resolved := v.Resolve()

	return BuildInfo{
		Commit: resolved.Commit,
		Date:   resolved.Date,
		Target: runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// DetectInstall resolves the current executable path for doctor report metadata.
func DetectInstall() InstallInfo {
	exe, err := os.Executable()
	if err != nil {
		return InstallInfo{}
	}

	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
		exe = resolved
	}

	return InstallInfo{
		Executable: exe,
		Method:     DetectInstallMethod(exe),
	}
}

// DetectInstallMethod infers the package manager or installation source from an executable path.
func DetectInstallMethod(exe string) string {
	if exe == "" {
		return ""
	}

	norm := strings.ToLower(strings.ReplaceAll(exe, "\\", "/"))
	base := pathBase(norm)

	switch {
	case containsAny(norm, "/opt/homebrew/", "/linuxbrew/", "/cellar/", "/homebrew/"):
		return "homebrew"
	case containsAny(norm, "/nix/store/", "/.nix-profile/", "/nix/var/nix/profiles/"):
		return "nix"
	case strings.Contains(norm, "/snap/"):
		return "snap"
	case containsAny(norm, "/flatpak/", "/var/lib/flatpak/"):
		return "flatpak"
	case strings.Contains(norm, "/.cargo/bin/"):
		return "cargo"
	case containsAny(norm, "/go/bin/", "/gopath/bin/"):
		return "go"
	case containsAny(norm, "/.local/share/uv/", "/uv/tools/"):
		return "uv"
	case containsAny(norm, "/.local/pipx/", "/pipx/venvs/"):
		return "pipx"
	case containsAny(norm, "/.local/share/pnpm/", "/pnpm/"):
		return "pnpm"
	case strings.Contains(norm, "/.bun/bin/"):
		return "bun"
	case containsAny(norm, "/node_modules/", "/.npm-global/", "/.nvm/", "/npm/"):
		return "npm"
	case containsAny(norm, "/scoop/apps/", "/scoop/shims/"):
		return "scoop"
	case containsAny(norm, "/programdata/chocolatey/", "/chocolatey/bin/"):
		return "chocolatey"
	case isDevExecutable(norm, base):
		return "dev"
	case isSystemExecutable(norm):
		return "system"
	default:
		return ""
	}
}

func pathBase(norm string) string {
	if _, base, ok := strings.CutLast(norm, "/"); ok {
		return base
	}

	return norm
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}

	return false
}

func isDevExecutable(norm string, base string) bool {
	if containsAny(norm, "/go-build", "/target/debug/", "/target/release/", "/zig-out/") {
		return true
	}

	return strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

func isSystemExecutable(norm string) bool {
	for _, prefix := range []string{
		"/usr/bin/",
		"/usr/local/bin/",
		"/bin/",
		"/sbin/",
		"/usr/sbin/",
		"/usr/local/sbin/",
	} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}

	return containsAny(norm, ":/windows/", ":/program files/", ":/program files (x86)/")
}

// ExitCode returns 1 when any check failed and 0 otherwise.
func ExitCode(r Report) int {
	if r.Summary().Fail > 0 {
		return 1
	}

	return 0
}

func pluralize(n int, singular string, plural string) string {
	if n == 1 {
		return "1 " + singular
	}

	return fmt.Sprintf("%d %s", n, plural)
}

func (p *Paths) isEmpty() bool {
	if p == nil {
		return true
	}

	return len(p.Config) == 0 && p.Data == "" && p.Cache == "" && p.State == "" && p.Log == "" &&
		len(p.Extra) == 0
}
