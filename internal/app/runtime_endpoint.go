package app

import (
	"fmt"
	"strings"
)

// SetSelectedEndpoint overrides the listen address and port of the currently
// selected profile for this session only; the profile file is not rewritten.
// The override is dropped when another profile is selected.
//
// Every bundled profile listens on port 502, which an unprivileged process
// cannot bind on Linux, so a headless frontend needs a way to move the
// endpoint without editing JSON on disk.
func (r *Runtime) SetSelectedEndpoint(listenAddress string, port int) error {
	listenAddress = strings.TrimSpace(listenAddress)
	if listenAddress == "" {
		return fmt.Errorf("listen address must not be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.syncServerLocked()
	if r.server != nil {
		return fmt.Errorf("stop the server before changing the endpoint")
	}
	if r.selectedPath == "" {
		return fmt.Errorf("no config selected")
	}

	cfg := r.selectedCfg
	cfg.ListenAddress = listenAddress
	cfg.Port = port
	if err := cfg.Validate(); err != nil {
		return err
	}
	r.selectedCfg = cfg
	return nil
}
