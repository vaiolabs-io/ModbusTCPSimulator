package app

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"modbustcpipserver/internal/modbus"
)

const defaultConfigName = "config.default_c.json"

// DiscoverConfigs scans root for server configs and guarantees at least one
// valid entry by creating the default profile when none is found.
//
// On Linux the per-user config dir is layered over the system config dir:
// scanning it also lists the shipped profiles, and a per-user file shadows the
// shipped file with the same relative path. When root is read-only the default
// profile is created in the per-user config dir instead.
func DiscoverConfigs(root string, logger *log.Logger) (modbus.DiscoveryResult, error) {
	return host.discoverConfigs(root, logger)
}

// SaveConfig writes cfg to selected.Path. When that location is read-only and
// a per-user config dir is available, the config is written there instead,
// keeping the relative path of the selected config. It returns the path that
// was written.
func SaveConfig(selected modbus.DiscoveredConfig, cfg modbus.Config) (string, error) {
	return host.saveConfig(selected, cfg)
}

func (e environment) discoverConfigs(root string, logger *log.Logger) (modbus.DiscoveryResult, error) {
	userRoot := e.userConfigRoot()
	isUserRoot := userRoot != "" && filepath.Clean(root) == userRoot
	if isUserRoot {
		if err := os.MkdirAll(userRoot, 0o700); err != nil {
			return modbus.DiscoveryResult{}, fmt.Errorf("create user config dir: %w", err)
		}
	}

	discovery, err := modbus.DiscoverConfigs(root)
	if err != nil {
		return modbus.DiscoveryResult{}, fmt.Errorf("scan configs in %s: %w", root, err)
	}

	if isUserRoot && isDir(e.systemConfigDir) {
		system, err := modbus.DiscoverConfigs(e.systemConfigDir)
		if err != nil {
			return modbus.DiscoveryResult{}, fmt.Errorf("scan configs in %s: %w", e.systemConfigDir, err)
		}
		discovery = mergeDiscovery(discovery, system)
		logger.Printf("configs in %s override the shipped configs in %s", userRoot, e.systemConfigDir)
	}

	if len(discovery.Valid) == 0 {
		defaultPath := filepath.Join(root, defaultConfigName)
		cfg, rendered, created, err := modbus.LoadOrCreateConfig(defaultPath)
		if err != nil && isNotWritable(err) && userRoot != "" && !isUserRoot {
			logger.Printf("config root %s is not writable; using user config dir %s for the default profile", root, userRoot)
			if mkdirErr := os.MkdirAll(userRoot, 0o700); mkdirErr != nil {
				return modbus.DiscoveryResult{}, fmt.Errorf("create user config dir: %w", mkdirErr)
			}
			defaultPath = filepath.Join(userRoot, defaultConfigName)
			cfg, rendered, created, err = modbus.LoadOrCreateConfig(defaultPath)
		}
		if err != nil {
			return modbus.DiscoveryResult{}, err
		}
		if created {
			logger.Printf("no valid JSON server configs found under %s", root)
			logger.Printf("created default profile config at %q", defaultPath)
			logger.Printf("generated config:\n%s", rendered)
		}

		discovery.Valid = append(discovery.Valid, modbus.DiscoveredConfig{
			Path:     defaultPath,
			RelPath:  defaultConfigName,
			Config:   cfg,
			Rendered: rendered,
		})
	}

	return discovery, nil
}

func (e environment) saveConfig(selected modbus.DiscoveredConfig, cfg modbus.Config) (string, error) {
	err := modbus.SaveConfig(selected.Path, cfg)
	if err == nil {
		return selected.Path, nil
	}

	userRoot := e.userConfigRoot()
	if userRoot == "" || !isNotWritable(err) {
		return "", err
	}

	relPath := selected.RelPath
	if !filepath.IsLocal(relPath) {
		relPath = filepath.Base(selected.Path)
	}
	userPath := filepath.Join(userRoot, relPath)
	if userPath == filepath.Clean(selected.Path) {
		return "", err
	}

	if mkdirErr := os.MkdirAll(filepath.Dir(userPath), 0o700); mkdirErr != nil {
		return "", fmt.Errorf("%w; create user config dir: %v", err, mkdirErr)
	}
	if saveErr := modbus.SaveConfig(userPath, cfg); saveErr != nil {
		return "", fmt.Errorf("%w; user config dir: %v", err, saveErr)
	}
	return userPath, nil
}

// mergeDiscovery adds the system entries that have no user file with the same
// relative path. The result keeps the user root as its root.
func mergeDiscovery(user, system modbus.DiscoveryResult) modbus.DiscoveryResult {
	shadowed := map[string]struct{}{}
	for _, item := range user.Valid {
		shadowed[item.RelPath] = struct{}{}
	}
	for _, item := range user.Invalid {
		shadowed[item.RelPath] = struct{}{}
	}

	for _, item := range system.Valid {
		if _, ok := shadowed[item.RelPath]; !ok {
			user.Valid = append(user.Valid, item)
		}
	}
	for _, item := range system.Invalid {
		if _, ok := shadowed[item.RelPath]; !ok {
			user.Invalid = append(user.Invalid, item)
		}
	}

	sort.SliceStable(user.Valid, func(i, j int) bool {
		return strings.ToLower(user.Valid[i].RelPath) < strings.ToLower(user.Valid[j].RelPath)
	})
	sort.SliceStable(user.Invalid, func(i, j int) bool {
		return strings.ToLower(user.Invalid[i].RelPath) < strings.ToLower(user.Invalid[j].RelPath)
	})
	return user
}

func isNotWritable(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
}
