package xdg

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	sourceDefault = "default"
	envConfigHome = "XDG_CONFIG_HOME"
	envDataHome   = "XDG_DATA_HOME"
	envCacheHome  = "XDG_CACHE_HOME"
	envStateHome  = "XDG_STATE_HOME"
	envRuntimeDir = "XDG_RUNTIME_DIR"
)

var (
	errEmptyAppName    = errors.New("xdg application name cannot be empty")
	errNoRuntimeDir    = errors.New("XDG_RUNTIME_DIR is not set to an absolute path")
	errNoHomeDirectory = errors.New("resolve user home directory")
)

// Dirs resolves XDG Base Directory paths for a single application without creating directories.
// Per the XDG Base Directory Specification, relative XDG_* environment values are ignored.
//
//exhaustruct:optional
type Dirs struct {
	App     string
	Env     func(string) string
	HomeDir string
	GOOS    string
}

// New returns a Dirs resolver for app using process environment and OS defaults.
func New(app string) Dirs {
	return Dirs{App: app}
}

// ConfigDir returns the application configuration directory and its resolution source.
func (d Dirs) ConfigDir() (string, string, error) {
	if err := d.validateApp(); err != nil {
		return "", "", err
	}

	if val, ok := d.absEnv(envConfigHome); ok {
		return filepath.Join(val, d.App), envConfigHome, nil
	}

	if d.goos() == "windows" {
		if appData, ok := d.absEnv("AppData"); ok {
			return filepath.Join(appData, d.App), "AppData", nil
		}
	}

	home, err := d.home()
	if err != nil {
		return "", "", err
	}

	return filepath.Join(home, ".config", d.App), sourceDefault, nil
}

// DataDir returns the application data directory and its resolution source.
func (d Dirs) DataDir() (string, string, error) {
	if err := d.validateApp(); err != nil {
		return "", "", err
	}

	if val, ok := d.absEnv(envDataHome); ok {
		return filepath.Join(val, d.App), envDataHome, nil
	}

	if d.goos() == "windows" {
		if localAppData, ok := d.absEnv("LocalAppData"); ok {
			return filepath.Join(localAppData, d.App), "LocalAppData", nil
		}
	}

	home, err := d.home()
	if err != nil {
		return "", "", err
	}

	return filepath.Join(home, ".local", "share", d.App), sourceDefault, nil
}

// CacheDir returns the application cache directory and its resolution source.
func (d Dirs) CacheDir() (string, string, error) {
	if err := d.validateApp(); err != nil {
		return "", "", err
	}

	if val, ok := d.absEnv(envCacheHome); ok {
		return filepath.Join(val, d.App), envCacheHome, nil
	}

	if d.goos() == "windows" {
		if localAppData, ok := d.absEnv("LocalAppData"); ok {
			return filepath.Join(localAppData, d.App, "Cache"), "LocalAppData", nil
		}
	}

	home, err := d.home()
	if err != nil {
		return "", "", err
	}

	if d.goos() == "darwin" {
		return filepath.Join(home, "Library", "Caches", d.App), sourceDefault, nil
	}

	return filepath.Join(home, ".cache", d.App), sourceDefault, nil
}

// StateDir returns the application state/log directory and its resolution source.
func (d Dirs) StateDir() (string, string, error) {
	if err := d.validateApp(); err != nil {
		return "", "", err
	}

	if val, ok := d.absEnv(envStateHome); ok {
		return filepath.Join(val, d.App), envStateHome, nil
	}

	if d.goos() == "windows" {
		if localAppData, ok := d.absEnv("LocalAppData"); ok {
			return filepath.Join(localAppData, d.App, "State"), "LocalAppData", nil
		}
	}

	home, err := d.home()
	if err != nil {
		return "", "", err
	}

	return filepath.Join(home, ".local", "state", d.App), sourceDefault, nil
}

// RuntimeDir returns the application runtime directory from XDG_RUNTIME_DIR when it is absolute.
func (d Dirs) RuntimeDir() (string, string, error) {
	if err := d.validateApp(); err != nil {
		return "", "", err
	}

	if val, ok := d.absEnv(envRuntimeDir); ok {
		return filepath.Join(val, d.App), envRuntimeDir, nil
	}

	return "", "", errNoRuntimeDir
}

func (d Dirs) validateApp() error {
	if strings.TrimSpace(d.App) == "" {
		return errEmptyAppName
	}

	return nil
}

func (d Dirs) goos() string {
	if d.GOOS != "" {
		return d.GOOS
	}

	return runtime.GOOS
}

func (d Dirs) env(key string) string {
	if d.Env != nil {
		return d.Env(key)
	}

	return os.Getenv(key)
}

func (d Dirs) absEnv(key string) (string, bool) {
	val := strings.TrimSpace(d.env(key))
	if val == "" || !filepath.IsAbs(val) {
		return "", false
	}

	return filepath.Clean(val), true
}

func (d Dirs) home() (string, error) {
	if d.HomeDir != "" {
		return filepath.Clean(d.HomeDir), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNoHomeDirectory, err)
	}

	return filepath.Clean(home), nil
}
