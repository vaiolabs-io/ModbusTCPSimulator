package modbus

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
)

const (
	// UnprivilegedFallbackPort is the first port tried when the configured port
	// is a privileged one (below 1024) that the current user may not bind.
	UnprivilegedFallbackPort = 50234

	// fallbackPortCount is how many consecutive ports, starting at
	// UnprivilegedFallbackPort, are tried so several instances can run at once.
	fallbackPortCount = 16

	firstUnprivilegedPort = 1024
)

// Endpoint describes where a running server listens.
type Endpoint struct {
	Address        string
	Port           int
	ConfiguredPort int
}

// Fallback reports whether the server listens on another port than configured.
func (e Endpoint) Fallback() bool {
	return e.Port != e.ConfiguredPort
}

func (e Endpoint) String() string {
	if e.Fallback() {
		return fmt.Sprintf("%s:%d (fallback from %d)", e.Address, e.Port, e.ConfiguredPort)
	}
	return fmt.Sprintf("%s:%d", e.Address, e.Port)
}

type listenFunc func(network, address string) (net.Listener, error)

// listenWithFallback binds host:port. Only when that is refused for lack of
// privileges on a port below 1024 does it try the fallback port range instead;
// every other error is returned as is. It returns the port that was bound.
func listenWithFallback(listen listenFunc, host string, port int, logger *log.Logger) (net.Listener, int, error) {
	address := fmt.Sprintf("%s:%d", host, port)
	listener, err := listen("tcp", address)
	if err == nil {
		return listener, port, nil
	}
	if port >= firstUnprivilegedPort || !errors.Is(err, fs.ErrPermission) {
		return nil, 0, fmt.Errorf("listen on %s: %w", address, err)
	}

	lastPort := UnprivilegedFallbackPort + fallbackPortCount - 1
	var fallbackErr error
	for candidate := UnprivilegedFallbackPort; candidate <= lastPort; candidate++ {
		fallbackAddress := fmt.Sprintf("%s:%d", host, candidate)
		listener, fallbackErr = listen("tcp", fallbackAddress)
		if fallbackErr == nil {
			logger.Printf("port %d requires elevated privileges on this system; listening on %s instead", port, fallbackAddress)
			return listener, candidate, nil
		}
	}

	return nil, 0, fmt.Errorf("listen on %s: %w; no fallback port available in %d-%d: %v",
		address, err, UnprivilegedFallbackPort, lastPort, fallbackErr)
}
