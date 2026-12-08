package app

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"modbustcpipserver/internal/modbus"
)

// testLayout is an installed-style layout in temp dirs: nothing portable next
// to the working directory or the executable unless a test creates it.
type testLayout struct {
	env       environment
	vars      map[string]string
	cwd       string
	exeDir    string
	home      string
	systemDir string
	userDir   string
}

func newTestLayout(t *testing.T, goos string) *testLayout {
	t.Helper()
	base := t.TempDir()
	l := &testLayout{
		vars:      map[string]string{},
		cwd:       filepath.Join(base, "work", "cwd"),
		exeDir:    filepath.Join(base, "usr", "bin"),
		home:      filepath.Join(base, "home"),
		systemDir: filepath.Join(base, "usr", "share", appDirName, "configs"),
	}
	l.userDir = filepath.Join(l.home, ".config", appDirName, "configs")
	for _, dir := range []string{l.cwd, l.exeDir, l.home} {
		mkdirAll(t, dir)
	}
	l.env = environment{
		goos:            goos,
		systemConfigDir: l.systemDir,
		getenv:          func(key string) string { return l.vars[key] },
		getwd:           func() (string, error) { return l.cwd, nil },
		executable:      func() (string, error) { return filepath.Join(l.exeDir, "modbus-sim"), nil },
		userHomeDir:     func() (string, error) { return l.home, nil },
	}
	return l
}

func mkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeConfig(t *testing.T, path string, port int) {
	t.Helper()
	mkdirAll(t, filepath.Dir(path))
	cfg := modbus.DefaultMS300Config()
	cfg.Port = port
	if err := modbus.SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
}

// makeReadOnly makes dir and its sub-directories read-only for the test, and
// skips the test when that has no effect (running as root).
func makeReadOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("read-only directories are not enforced for root")
	}
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range dirs {
		if err := os.Chmod(path, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, path := range dirs {
			_ = os.Chmod(path, 0o755)
		}
	})
}

func discardLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func resolve(t *testing.T, l *testLayout) string {
	t.Helper()
	root, err := l.env.resolveConfigRoot()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestResolveConfigRootOrderOnLinux(t *testing.T) {
	l := newTestLayout(t, "linux")

	if got := resolve(t, l); got != l.userDir {
		t.Fatalf("nothing installed: got %s, want user dir %s", got, l.userDir)
	}
	if isDir(l.userDir) {
		t.Fatalf("resolving must not create %s", l.userDir)
	}

	mkdirAll(t, l.systemDir)
	if got := resolve(t, l); got != l.systemDir {
		t.Fatalf("system dir present: got %s, want %s", got, l.systemDir)
	}

	mkdirAll(t, l.userDir)
	if got := resolve(t, l); got != l.systemDir {
		t.Fatalf("empty user dir must not win: got %s, want %s", got, l.systemDir)
	}

	writeConfig(t, filepath.Join(l.userDir, "FrequencyDrive", "Delta", "delta_ms300_drive_c.json"), 1502)
	if got := resolve(t, l); got != l.userDir {
		t.Fatalf("user dir with a config: got %s, want %s", got, l.userDir)
	}

	mkdirAll(t, filepath.Join(l.exeDir, "configs"))
	if got, want := resolve(t, l), filepath.Join(l.exeDir, "configs"); got != want {
		t.Fatalf("portable layout next to the executable: got %s, want %s", got, want)
	}

	mkdirAll(t, filepath.Join(filepath.Dir(l.cwd), "configs"))
	if got, want := resolve(t, l), filepath.Join(filepath.Dir(l.cwd), "configs"); got != want {
		t.Fatalf("portable layout above the working directory: got %s, want %s", got, want)
	}

	l.vars[ConfigDirEnv] = filepath.Join(l.home, "override")
	if got, want := resolve(t, l), filepath.Join(l.home, "override"); got != want {
		t.Fatalf("env override: got %s, want %s", got, want)
	}
}

func TestUserConfigRootHonoursXDGConfigHome(t *testing.T) {
	l := newTestLayout(t, "linux")

	l.vars["XDG_CONFIG_HOME"] = filepath.Join(l.home, "xdg")
	if got, want := l.env.userConfigRoot(), filepath.Join(l.home, "xdg", appDirName, "configs"); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}

	l.vars["XDG_CONFIG_HOME"] = "relative/path"
	if got := l.env.userConfigRoot(); got != l.userDir {
		t.Fatalf("relative XDG_CONFIG_HOME must be ignored: got %s, want %s", got, l.userDir)
	}

	l.env.userHomeDir = func() (string, error) { return "", errors.New("no home") }
	if got := l.env.userConfigRoot(); got != "" {
		t.Fatalf("no home: got %s, want empty", got)
	}
}

func TestResolveConfigRootOtherPlatformsStayPortable(t *testing.T) {
	for _, goos := range []string{"windows", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			l := newTestLayout(t, goos)
			mkdirAll(t, l.systemDir)
			writeConfig(t, filepath.Join(l.userDir, "user_c.json"), 1502)

			if got := l.env.userConfigRoot(); got != "" {
				t.Fatalf("user config root: got %s, want empty", got)
			}
			if got, want := resolve(t, l), filepath.Join(l.cwd, "configs"); got != want {
				t.Fatalf("no portable layout: got %s, want %s", got, want)
			}

			mkdirAll(t, filepath.Join(l.exeDir, "configs"))
			if got, want := resolve(t, l), filepath.Join(l.exeDir, "configs"); got != want {
				t.Fatalf("portable layout: got %s, want %s", got, want)
			}
			if got, err := l.env.detectProjectRoot(); err != nil || got != l.exeDir {
				t.Fatalf("project root: got %s, %v, want %s", got, err, l.exeDir)
			}
		})
	}
}

func TestDiscoverConfigsCreatesUserDirOnDemand(t *testing.T) {
	l := newTestLayout(t, "linux")

	discovery, err := l.env.discoverConfigs(resolve(t, l), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(l.userDir, defaultConfigName)
	if len(discovery.Valid) != 1 || discovery.Valid[0].Path != want {
		t.Fatalf("got %+v, want only %s", paths(discovery), want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverConfigsLayersUserOverSystem(t *testing.T) {
	l := newTestLayout(t, "linux")
	shared := filepath.Join("FrequencyDrive", "Delta", "delta_ms300_drive_c.json")
	writeConfig(t, filepath.Join(l.systemDir, shared), 502)
	writeConfig(t, filepath.Join(l.systemDir, "FrequencyDrive", "ABB", "abb_fena_drive_c.json"), 503)
	writeConfig(t, filepath.Join(l.userDir, shared), 1502)
	writeConfig(t, filepath.Join(l.userDir, "mine_c.json"), 1600)

	root := resolve(t, l)
	if root != l.userDir {
		t.Fatalf("got root %s, want %s", root, l.userDir)
	}
	discovery, err := l.env.discoverConfigs(root, discardLogger())
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		filepath.Join(l.systemDir, "FrequencyDrive", "ABB", "abb_fena_drive_c.json"),
		filepath.Join(l.userDir, shared),
		filepath.Join(l.userDir, "mine_c.json"),
	}
	got := paths(discovery)
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if discovery.Valid[1].Config.Port != 1502 {
		t.Fatalf("user file must shadow the system file, got port %d", discovery.Valid[1].Config.Port)
	}
}

func TestDiscoverConfigsDoesNotLayerOtherRoots(t *testing.T) {
	l := newTestLayout(t, "linux")
	writeConfig(t, filepath.Join(l.systemDir, "system_c.json"), 502)
	custom := filepath.Join(l.home, "custom")
	writeConfig(t, filepath.Join(custom, "custom_c.json"), 1502)

	discovery, err := l.env.discoverConfigs(custom, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(discovery); len(got) != 1 || got[0] != filepath.Join(custom, "custom_c.json") {
		t.Fatalf("got %v, want only the custom config", got)
	}
}

func TestDiscoverConfigsDefaultFallsBackToUserDir(t *testing.T) {
	l := newTestLayout(t, "linux")
	mkdirAll(t, l.systemDir)
	makeReadOnly(t, l.systemDir)

	root := resolve(t, l)
	if root != l.systemDir {
		t.Fatalf("got root %s, want %s", root, l.systemDir)
	}
	discovery, err := l.env.discoverConfigs(root, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(l.userDir, defaultConfigName)
	if got := paths(discovery); len(got) != 1 || got[0] != want {
		t.Fatalf("got %v, want only %s", got, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
	if got := resolve(t, l); got != l.userDir {
		t.Fatalf("next start: got root %s, want %s", got, l.userDir)
	}
}

func TestDiscoverConfigsReadOnlyRootFailsWithoutUserDir(t *testing.T) {
	l := newTestLayout(t, "windows")
	root := filepath.Join(l.cwd, "configs")
	mkdirAll(t, root)
	makeReadOnly(t, root)

	if _, err := l.env.discoverConfigs(root, discardLogger()); !isNotWritable(err) {
		t.Fatalf("got %v, want a permission error", err)
	}
	if isDir(l.userDir) {
		t.Fatalf("%s must not be created off Linux", l.userDir)
	}
}

func TestSaveConfigFallsBackToUserDir(t *testing.T) {
	l := newTestLayout(t, "linux")
	relPath := filepath.Join("FrequencyDrive", "Delta", "delta_ms300_drive_c.json")
	systemPath := filepath.Join(l.systemDir, relPath)
	writeConfig(t, systemPath, 502)
	makeReadOnly(t, l.systemDir)
	if err := os.Chmod(systemPath, 0o444); err != nil {
		t.Fatal(err)
	}

	discovery, err := l.env.discoverConfigs(resolve(t, l), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	selected := discovery.Valid[0]
	cfg := selected.Config
	cfg.Port = 1502

	saved, err := l.env.saveConfig(selected, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(l.userDir, relPath); saved != want {
		t.Fatalf("saved to %s, want %s", saved, want)
	}
	if loaded, err := modbus.LoadConfig(saved); err != nil || loaded.Port != 1502 {
		t.Fatalf("user copy: port %d, err %v", loaded.Port, err)
	}
	if loaded, err := modbus.LoadConfig(systemPath); err != nil || loaded.Port != 502 {
		t.Fatalf("system file must be untouched: port %d, err %v", loaded.Port, err)
	}

	// The next start picks the user dir and still lists the edited profile once.
	discovery, err = l.env.discoverConfigs(resolve(t, l), discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(discovery); len(got) != 1 || got[0] != saved {
		t.Fatalf("got %v, want only %s", got, saved)
	}
}

func TestSaveConfigWritableTargetStaysInPlace(t *testing.T) {
	l := newTestLayout(t, "linux")
	path := filepath.Join(l.cwd, "configs", "device_c.json")
	writeConfig(t, path, 502)

	cfg := modbus.DefaultMS300Config()
	cfg.Port = 1502
	saved, err := l.env.saveConfig(modbus.DiscoveredConfig{Path: path, RelPath: "device_c.json"}, cfg)
	if err != nil || saved != path {
		t.Fatalf("saved to %s, err %v, want %s", saved, err, path)
	}
	if isDir(l.userDir) {
		t.Fatalf("%s must not be created for a writable target", l.userDir)
	}
}

func TestSaveConfigOutsideRootUsesBaseName(t *testing.T) {
	l := newTestLayout(t, "linux")
	dir := filepath.Join(l.home, "elsewhere")
	path := filepath.Join(dir, "device_c.json")
	writeConfig(t, path, 502)
	makeReadOnly(t, dir)
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}

	saved, err := l.env.saveConfig(modbus.DiscoveredConfig{Path: path, RelPath: path}, modbus.DefaultMS300Config())
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(l.userDir, "device_c.json"); saved != want {
		t.Fatalf("saved to %s, want %s", saved, want)
	}
}

func TestSaveConfigReadOnlyFailsWithoutUserDir(t *testing.T) {
	l := newTestLayout(t, "darwin")
	path := filepath.Join(l.cwd, "configs", "device_c.json")
	writeConfig(t, path, 502)
	makeReadOnly(t, filepath.Dir(path))
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}

	_, err := l.env.saveConfig(modbus.DiscoveredConfig{Path: path, RelPath: "device_c.json"}, modbus.DefaultMS300Config())
	if !isNotWritable(err) {
		t.Fatalf("got %v, want a permission error", err)
	}
}

func paths(discovery modbus.DiscoveryResult) []string {
	out := make([]string, 0, len(discovery.Valid))
	for _, item := range discovery.Valid {
		out = append(out, item.Path)
	}
	return out
}
