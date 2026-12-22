package xdg_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zigai/naja/xdg"
)

func TestXDGIgnoresRelativeEnvPathsAndNeverCreatesDirs(t *testing.T) {
	t.Parallel()

	home := filepath.Join(t.TempDir(), "home")
	envMap := map[string]string{
		"XDG_CONFIG_HOME": "relative/config",
		"XDG_DATA_HOME":   "./relative/data",
		"XDG_CACHE_HOME":  "../relative/cache",
		"XDG_STATE_HOME":  "rel-state",
		"XDG_RUNTIME_DIR": "rel-runtime",
	}

	d := xdg.Dirs{
		App:     "demo",
		HomeDir: home,
		GOOS:    "linux",
		Env:     func(k string) string { return envMap[k] },
	}

	cfg, src, err := d.ConfigDir()
	if err != nil || src != "default" || cfg != filepath.Join(home, ".config", "demo") {
		t.Fatalf("ConfigDir = (%q, %q, %v)", cfg, src, err)
	}

	data, src, err := d.DataDir()
	if err != nil || src != "default" || data != filepath.Join(home, ".local", "share", "demo") {
		t.Fatalf("DataDir = (%q, %q, %v)", data, src, err)
	}

	cache, src, err := d.CacheDir()
	if err != nil || src != "default" || cache != filepath.Join(home, ".cache", "demo") {
		t.Fatalf("CacheDir = (%q, %q, %v)", cache, src, err)
	}

	state, src, err := d.StateDir()
	if err != nil || src != "default" || state != filepath.Join(home, ".local", "state", "demo") {
		t.Fatalf("StateDir = (%q, %q, %v)", state, src, err)
	}

	if _, _, err := d.RuntimeDir(); err == nil {
		t.Fatal("RuntimeDir accepted relative XDG_RUNTIME_DIR")
	}

	// Ensure no directory was created on disk.
	if _, statErr := os.Stat(home); !os.IsNotExist(statErr) {
		t.Fatalf("xdg resolution created directory at %s", home)
	}
}

func TestXDGAbsoluteEnvOverrides(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	envMap := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(base, "cfg"),
		"XDG_STATE_HOME":  filepath.Join(base, "state"),
		"XDG_RUNTIME_DIR": filepath.Join(base, "run"),
	}

	d := xdg.Dirs{
		App:     "demo",
		HomeDir: filepath.Join(base, "home"),
		GOOS:    "linux",
		Env:     func(k string) string { return envMap[k] },
	}

	cfg, src, err := d.ConfigDir()
	if err != nil || src != "XDG_CONFIG_HOME" || cfg != filepath.Join(base, "cfg", "demo") {
		t.Fatalf("ConfigDir = (%q, %q, %v)", cfg, src, err)
	}

	state, src, err := d.StateDir()
	if err != nil || src != "XDG_STATE_HOME" || state != filepath.Join(base, "state", "demo") {
		t.Fatalf("StateDir = (%q, %q, %v)", state, src, err)
	}

	runDir, src, err := d.RuntimeDir()
	if err != nil || src != "XDG_RUNTIME_DIR" || runDir != filepath.Join(base, "run", "demo") {
		t.Fatalf("RuntimeDir = (%q, %q, %v)", runDir, src, err)
	}
}
