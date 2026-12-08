package app

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"modbustcpipserver/internal/modbus"
)

const (
	// ConfigDirEnv names the environment variable that overrides config root
	// discovery on every platform.
	ConfigDirEnv = "MODBUS_SIM_CONFIG_DIR"

	// SystemConfigDir holds the read-only device profiles shipped by the Linux
	// .deb/.rpm packages.
	SystemConfigDir = "/usr/share/modbus-tcp-simulator/configs"

	appDirName = "modbus-tcp-simulator"
)

// environment carries every host lookup used for path resolution, so tests can
// replace them instead of depending on the real $HOME or /usr/share.
type environment struct {
	goos            string
	systemConfigDir string
	getenv          func(string) string
	getwd           func() (string, error)
	executable      func() (string, error)
	userHomeDir     func() (string, error)
}

var host = environment{
	goos:            runtime.GOOS,
	systemConfigDir: SystemConfigDir,
	getenv:          os.Getenv,
	getwd:           os.Getwd,
	executable:      os.Executable,
	userHomeDir:     os.UserHomeDir,
}

// DetectProjectRoot returns the portable application root: the first of the
// working directory, the executable directory or their parents that holds a
// configs directory. It falls back to the working directory.
func DetectProjectRoot() (string, error) {
	return host.detectProjectRoot()
}

func ConfigRoot(projectRoot string) string {
	return filepath.Join(projectRoot, "configs")
}

// ResolveConfigRoot returns the directory that is scanned for server configs.
//
// The order is: the MODBUS_SIM_CONFIG_DIR override, then the portable layout
// (see DetectProjectRoot). On Linux an installed package has no portable
// layout, so it continues with the per-user config dir when that already holds
// a config, then the system config dir when it exists, and finally the
// per-user config dir, which is created on first use.
func ResolveConfigRoot() (string, error) {
	return host.resolveConfigRoot()
}

// UserConfigRoot returns the writable per-user config dir
// ($XDG_CONFIG_HOME/modbus-tcp-simulator/configs). It is empty on platforms
// other than Linux, where the application only uses the portable layout.
func UserConfigRoot() string {
	return host.userConfigRoot()
}

func (e environment) detectProjectRoot() (string, error) {
	if root, ok := e.portableRoot(); ok {
		return root, nil
	}

	if cwd, err := e.getwd(); err == nil {
		return cwd, nil
	}

	return "", fmt.Errorf("could not determine project root")
}

func (e environment) portableRoot() (string, bool) {
	candidates := []string{}

	if cwd, err := e.getwd(); err == nil {
		candidates = append(candidates, cwd, filepath.Dir(cwd))
	}

	if exePath, err := e.executable(); err == nil {
		exeDir := filepath.Dir(exePath)
		candidates = append(candidates, exeDir, filepath.Dir(exeDir))
	}

	seen := map[string]struct{}{}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		candidate = filepath.Clean(candidate)
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}
		if looksLikeRuntimeRoot(candidate) {
			return candidate, true
		}
	}

	return "", false
}

func (e environment) resolveConfigRoot() (string, error) {
	if override := strings.TrimSpace(e.getenv(ConfigDirEnv)); override != "" {
		return filepath.Clean(override), nil
	}

	if root, ok := e.portableRoot(); ok {
		return ConfigRoot(root), nil
	}

	userRoot := e.userConfigRoot()
	if userRoot != "" && containsConfigFile(userRoot) {
		return userRoot, nil
	}
	if e.goos == "linux" && isDir(e.systemConfigDir) {
		return e.systemConfigDir, nil
	}
	if userRoot != "" {
		return userRoot, nil
	}

	projectRoot, err := e.detectProjectRoot()
	if err != nil {
		return "", err
	}
	return ConfigRoot(projectRoot), nil
}

func (e environment) userConfigRoot() string {
	if e.goos != "linux" {
		return ""
	}

	base := e.getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		home, err := e.userHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return ""
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, appDirName, "configs")
}

func looksLikeRuntimeRoot(path string) bool {
	return isDir(filepath.Join(path, "configs"))
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func containsConfigFile(root string) bool {
	found := false
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() && modbus.IsConfigFileName(d.Name()) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}
