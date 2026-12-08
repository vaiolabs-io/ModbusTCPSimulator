// Command webhmi serves the Modbus TCP simulator's browser UI over HTTP so
// the simulator can run headless and be controlled from another machine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"modbustcpipserver/internal/app"
	"modbustcpipserver/internal/web"
)

const (
	tokenEnv       = "MODBUS_SIM_WEB_TOKEN"
	minTokenLength = 16
)

// version is overridable at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	logger := log.New(os.Stdout, "webhmi ", log.LstdFlags|log.Lmicroseconds)
	if err := run(logger); err != nil {
		logger.Printf("fatal: %v", err)
		os.Exit(1)
	}
}

func run(logger *log.Logger) error {
	listen := flag.String("listen", "127.0.0.1:8080", "HTTP listen address (host:port)")
	configDir := flag.String("config-dir", "", "directory to scan for *_c.json profiles (default: the configs directory next to the binary or working directory)")
	tokenFlag := flag.String("token", "", "access token; prefer the "+tokenEnv+" environment variable, which does not show up in the process list")
	allowedHosts := flag.String("allowed-hosts", "", "comma-separated DNS names this UI may be reached under, besides IP addresses and localhost")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (PEM); enables HTTPS together with -tls-key")
	tlsKey := flag.String("tls-key", "", "TLS private key file (PEM)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return nil
	}
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flag.Arg(0))
	}
	if (*tlsCert == "") != (*tlsKey == "") {
		return errors.New("-tls-cert and -tls-key must be given together")
	}
	useTLS := *tlsCert != ""

	token := *tokenFlag
	if token == "" {
		token = os.Getenv(tokenEnv)
	}
	token = strings.TrimSpace(token)

	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return fmt.Errorf("invalid -listen %q: %w", *listen, err)
	}
	loopback := isLoopbackHost(host)

	// This UI can open listeners and change simulated values, so it is never
	// exposed to a network without a token. There is deliberately no opt-out
	// flag: the supported token-less setups are loopback plus an SSH tunnel
	// or a reverse proxy that connects to loopback.
	if !loopback {
		if token == "" {
			return fmt.Errorf("refusing to listen on non-loopback address %s without an access token: set %s (for example to the output of `openssl rand -hex 24`) or pass -token, or keep -listen on 127.0.0.1 and reach it through an SSH tunnel", *listen, tokenEnv)
		}
		if len(token) < minTokenLength {
			return fmt.Errorf("access token is too short for a network-facing listener: use at least %d characters", minTokenLength)
		}
	}

	configRoot, err := resolveConfigRoot(*configDir)
	if err != nil {
		return err
	}

	runtime := app.NewRuntime(configRoot)
	discovery, err := runtime.Discover()
	if err != nil {
		return err
	}
	logger.Printf("config root %s: %d valid profiles, %d invalid", configRoot, len(discovery.Valid), len(discovery.Invalid))
	for _, item := range discovery.Invalid {
		logger.Printf("invalid profile %s: %v", item.RelPath, item.Err)
	}

	hosts := splitList(*allowedHosts)
	if name, err := os.Hostname(); err == nil && name != "" {
		hosts = append(hosts, name)
	}

	webServer, err := web.New(runtime, web.Options{
		Token:         token,
		AllowedHosts:  hosts,
		SecureCookies: useTLS,
		Version:       version,
		Logger:        logger,
	})
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *listen, err)
	}
	httpServer := web.NewHTTPServer(*listen, webServer.Handler(), logger)

	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	logger.Printf("web UI listening on %s://%s", scheme, listener.Addr())
	switch {
	case !loopback && !useTLS:
		logger.Printf("WARNING: listening on a non-loopback address over plain HTTP. The access token and all traffic cross the network unencrypted; anyone holding the token can start Modbus listeners and change simulated values. Use -tls-cert/-tls-key, a TLS reverse proxy, or bind to 127.0.0.1 and use an SSH tunnel.")
	case !loopback:
		logger.Printf("WARNING: listening on a non-loopback address. Anyone holding the access token can start Modbus listeners and change simulated values.")
	case token == "":
		logger.Printf("no access token set: any local user of this machine can open the UI")
	}
	if token != "" {
		logger.Printf("access token required (sign in through the UI or send \"Authorization: Bearer <token>\")")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		if useTLS {
			serveErr <- httpServer.ServeTLS(listener, *tlsCert, *tlsKey)
			return
		}
		serveErr <- httpServer.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		_ = webServer.Stop()
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	stop()

	logger.Printf("shutting down")
	// Modbus first, so clients are released while the UI can still report it.
	if err := webServer.Stop(); err != nil {
		logger.Printf("stop modbus server: %v", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		_ = httpServer.Close()
		logger.Printf("http shutdown: %v", err)
	}
	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	logger.Printf("stopped")
	return nil
}

// resolveConfigRoot decides which directory is scanned for profiles. Without
// an override it resolves exactly as cmd/fynehmi does (DetectProjectRoot +
// ConfigRoot). It is the single place to rewire if that logic moves.
func resolveConfigRoot(override string) (string, error) {
	if override = strings.TrimSpace(override); override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("resolve -config-dir: %w", err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("-config-dir: %w", err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("-config-dir %s is not a directory", abs)
		}
		return abs, nil
	}

	projectRoot, err := app.DetectProjectRoot()
	if err != nil {
		return "", err
	}
	root := app.ConfigRoot(projectRoot)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return "", fmt.Errorf("no configs directory found at %s; pass -config-dir", root)
	}
	return root, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func splitList(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
