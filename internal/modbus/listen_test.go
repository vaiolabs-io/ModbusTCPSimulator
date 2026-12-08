package modbus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

type stubListener struct {
	net.Listener
	address string
}

// stubListen fails for the addresses in failures and records every attempt.
func stubListen(failures map[string]error, attempts *[]string) listenFunc {
	return func(_, address string) (net.Listener, error) {
		*attempts = append(*attempts, address)
		if err, ok := failures[address]; ok {
			return nil, err
		}
		return stubListener{address: address}, nil
	}
}

func bindError(errno syscall.Errno) error {
	return &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
}

func TestListenWithFallback(t *testing.T) {
	denied := bindError(syscall.EACCES)
	inUse := bindError(syscall.EADDRINUSE)

	allBusy := map[string]error{"127.0.0.1:502": denied}
	for i := 0; i < fallbackPortCount; i++ {
		allBusy[fmt.Sprintf("127.0.0.1:%d", UnprivilegedFallbackPort+i)] = inUse
	}

	tests := []struct {
		name         string
		port         int
		failures     map[string]error
		wantPort     int
		wantErr      error
		wantAttempts int
	}{
		{name: "configured port available", port: 502, wantPort: 502, wantAttempts: 1},
		{
			name:         "privileged port denied",
			port:         502,
			failures:     map[string]error{"127.0.0.1:502": denied},
			wantPort:     UnprivilegedFallbackPort,
			wantAttempts: 2,
		},
		{
			name: "first fallback ports busy",
			port: 502,
			failures: map[string]error{
				"127.0.0.1:502":   denied,
				"127.0.0.1:50234": inUse,
				"127.0.0.1:50235": inUse,
			},
			wantPort:     UnprivilegedFallbackPort + 2,
			wantAttempts: 4,
		},
		{
			name:         "privileged port in use",
			port:         502,
			failures:     map[string]error{"127.0.0.1:502": inUse},
			wantErr:      syscall.EADDRINUSE,
			wantAttempts: 1,
		},
		{
			name:         "unprivileged port denied",
			port:         1024,
			failures:     map[string]error{"127.0.0.1:1024": denied},
			wantErr:      fs.ErrPermission,
			wantAttempts: 1,
		},
		{
			name:         "fallback range exhausted",
			port:         502,
			failures:     allBusy,
			wantErr:      fs.ErrPermission,
			wantAttempts: 1 + fallbackPortCount,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempts []string
			var logs bytes.Buffer
			listener, port, err := listenWithFallback(stubListen(tt.failures, &attempts), "127.0.0.1", tt.port, log.New(&logs, "", 0))

			if len(attempts) != tt.wantAttempts {
				t.Fatalf("attempts: got %v, want %d", attempts, tt.wantAttempts)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				if logs.Len() != 0 {
					t.Fatalf("unexpected log output: %s", logs.String())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if port != tt.wantPort {
				t.Fatalf("got port %d, want %d", port, tt.wantPort)
			}
			if want := fmt.Sprintf("127.0.0.1:%d", tt.wantPort); listener.(stubListener).address != want {
				t.Fatalf("got listener on %s, want %s", listener.(stubListener).address, want)
			}
			wantLog := fmt.Sprintf("port %d requires elevated privileges on this system; listening on 127.0.0.1:%d instead", tt.port, tt.wantPort)
			if fallback := tt.wantPort != tt.port; fallback != strings.Contains(logs.String(), wantLog) {
				t.Fatalf("fallback=%t, log output: %q", fallback, logs.String())
			}
		})
	}
}

func TestListenWithFallbackExhaustedNamesRange(t *testing.T) {
	failures := map[string]error{"127.0.0.1:502": bindError(syscall.EACCES)}
	for i := 0; i < fallbackPortCount; i++ {
		failures[fmt.Sprintf("127.0.0.1:%d", UnprivilegedFallbackPort+i)] = bindError(syscall.EADDRINUSE)
	}
	var attempts []string
	_, _, err := listenWithFallback(stubListen(failures, &attempts), "127.0.0.1", 502, log.New(io.Discard, "", 0))
	if err == nil || !strings.Contains(err.Error(), "no fallback port available in 50234-50249") {
		t.Fatalf("got %v, want the fallback range in the error", err)
	}
}

func TestEndpointString(t *testing.T) {
	if got := (Endpoint{Address: "127.0.0.1", Port: 502, ConfiguredPort: 502}).String(); got != "127.0.0.1:502" {
		t.Fatalf("got %q", got)
	}
	if got := (Endpoint{Address: "127.0.0.1", Port: 50234, ConfiguredPort: 502}).String(); got != "127.0.0.1:50234 (fallback from 502)" {
		t.Fatalf("got %q", got)
	}
}

func TestServerFallsBackWhenPrivilegedPortIsDenied(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:502")
	if err == nil {
		_ = probe.Close()
		t.Skip("this user may bind port 502")
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Skipf("port 502 is unavailable for another reason: %v", err)
	}

	cfg := DefaultMS300Config()
	cfg.ListenAddress = "127.0.0.1"
	cfg.Port = 502
	server := NewServer(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-server.Ready():
	case err := <-done:
		done <- err
		t.Fatalf("server did not start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not become ready")
	}

	endpoint, ok := server.Endpoint()
	if !ok || !endpoint.Fallback() {
		t.Fatalf("got endpoint %+v, ok=%t, want a fallback endpoint", endpoint, ok)
	}
	if endpoint.Port < UnprivilegedFallbackPort || endpoint.Port >= UnprivilegedFallbackPort+fallbackPortCount {
		t.Fatalf("got port %d outside the fallback range", endpoint.Port)
	}
	if server.Config().Port != 502 {
		t.Fatalf("configured port changed to %d", server.Config().Port)
	}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", endpoint.Port), 2*time.Second)
	if err != nil {
		t.Fatalf("connect to fallback port: %v", err)
	}
	_ = conn.Close()
}
