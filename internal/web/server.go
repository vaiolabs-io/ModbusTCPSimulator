// Package web serves the browser frontend of the simulator: a small JSON API
// over app.Runtime plus the embedded static UI.
package web

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"modbustcpipserver/internal/app"
)

//go:embed static
var staticFiles embed.FS

const (
	// maxBodyBytes caps every request body. The largest legitimate payload is
	// a login token or a single register write.
	maxBodyBytes = 16 << 10

	// maxLogLines caps how many log lines one state response carries.
	maxLogLines = 2000
)

// Options configures a Server.
type Options struct {
	// Token is the shared access token. Empty disables authentication, which
	// the caller must only allow on a loopback listener.
	Token string
	// AllowedHosts lists extra DNS names accepted in the Host header. IP
	// literals and "localhost" are always accepted.
	AllowedHosts []string
	// SecureCookies marks the session cookie Secure (set when serving TLS).
	SecureCookies bool
	// Version is shown in the UI footer.
	Version string
	// Logger receives the audit log of state-changing requests.
	Logger *log.Logger
}

// Server is the HTTP frontend. Create it with New and mount Handler.
type Server struct {
	rt     *app.Runtime
	opts   Options
	logger *log.Logger
	hosts  map[string]struct{}
	auth   *authenticator
	static http.Handler
	index  []byte
	mux    *http.ServeMux

	// mu serialises every call into rt. Runtime has its own mutex, but
	// SnapshotData and RegisterMap read the selected config's slices after
	// releasing it while SetBoolValue/SetRegisterValue write them, so
	// concurrent HTTP requests would race without this.
	mu         sync.Mutex
	generation uint64
	lastError  string
	override   *endpointOverride
}

type endpointOverride struct {
	id            string
	listenAddress string
	port          int
}

// New builds a Server around rt. Discover must already have been called on rt.
func New(rt *app.Runtime, opts Options) (*Server, error) {
	if rt == nil {
		return nil, errors.New("web: runtime is nil")
	}
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		return nil, err
	}

	logger := opts.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	s := &Server{
		rt:         rt,
		opts:       opts,
		logger:     logger,
		hosts:      map[string]struct{}{"localhost": {}},
		auth:       newAuthenticator(opts.Token),
		static:     http.StripPrefix("/static/", http.FileServerFS(sub)),
		index:      index,
		generation: 1,
	}
	for _, host := range opts.AllowedHosts {
		host = normalizeHost(host)
		if host != "" {
			s.hosts[host] = struct{}{}
		}
	}
	s.routes()
	return s, nil
}

// Handler returns the root handler including all security middleware.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serve)
}

func (s *Server) routes() {
	mux := http.NewServeMux()

	// Open endpoints: needed before a session exists.
	s.route(mux, http.MethodGet, "/api/health", false, s.handleHealth)
	s.route(mux, http.MethodGet, "/api/session", false, s.handleSession)
	s.route(mux, http.MethodPost, "/api/login", false, s.handleLogin)
	s.route(mux, http.MethodPost, "/api/logout", false, s.handleLogout)

	s.route(mux, http.MethodGet, "/api/profiles", true, s.handleProfiles)
	s.route(mux, http.MethodPost, "/api/profiles/rescan", true, s.handleRescan)
	s.route(mux, http.MethodPost, "/api/profiles/select", true, s.handleSelect)
	s.route(mux, http.MethodGet, "/api/profile", true, s.handleProfile)
	s.route(mux, http.MethodPost, "/api/endpoint", true, s.handleEndpoint)
	s.route(mux, http.MethodPost, "/api/server/start", true, s.handleStart)
	s.route(mux, http.MethodPost, "/api/server/stop", true, s.handleStop)
	s.route(mux, http.MethodGet, "/api/state", true, s.handleState)
	s.route(mux, http.MethodPost, "/api/registers", true, s.handleWrite)
	s.route(mux, http.MethodGet, "/api/export/log", true, s.handleExportLog)
	s.route(mux, http.MethodGet, "/api/export/registers.csv", true, s.handleExportCSV)

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such API endpoint")
	})
	mux.Handle("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		s.static.ServeHTTP(w, r)
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method == http.MethodGet {
			_, _ = w.Write(s.index)
		}
	})
	s.mux = mux
}

// route registers a single-method JSON endpoint. The method is checked here
// rather than with a mux pattern so that a wrong method gets a JSON error.
func (s *Server) route(mux *http.ServeMux, method, path string, needAuth bool, handler http.HandlerFunc) {
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use "+method+" for "+path)
			return
		}
		if needAuth && !s.auth.authorized(r) {
			if s.auth.throttled(r) {
				writeThrottled(w)
				return
			}
			if r.Header.Get("Authorization") != "" {
				s.auth.recordFailure(r)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="modbus-simulator"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "sign in with the access token")
			return
		}
		handler(w, r)
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy",
		"default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
			"connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		h.Set("Cache-Control", "no-store")
	}

	// DNS-rebinding defence: a rebinding page reaches us under the attacker's
	// DNS name, so only IP literals, localhost and configured names pass.
	if !s.hostAllowed(r.Host) {
		writeError(w, http.StatusForbidden, "host_not_allowed",
			fmt.Sprintf("host %q is not allowed; use the IP address or start with -allowed-hosts", r.Host))
		return
	}

	mutating := r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
	if mutating {
		if msg := crossOriginProblem(r); msg != "" {
			writeError(w, http.StatusForbidden, "cross_origin", msg)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		s.mux.ServeHTTP(rec, r)
		s.logger.Printf("http %s %s from %s -> %d", r.Method, r.URL.Path, remoteIP(r), rec.status)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// crossOriginProblem implements the CSRF defence for state-changing requests.
// It returns an empty string when the request is acceptable.
//
// Three independent checks: the browser's own Sec-Fetch-Site verdict, the
// Origin header against the Host the request was sent to, and a JSON content
// type, which a cross-origin page cannot send without a CORS preflight that
// this server never answers.
func crossOriginProblem(r *http.Request) string {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "", "same-origin", "none":
	default:
		return "cross-site request refused"
	}

	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return "request origin does not match this server"
		}
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return "Content-Type must be application/json"
	}
	return ""
}

func (s *Server) hostAllowed(hostport string) bool {
	host := normalizeHost(hostport)
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	_, ok := s.hosts[host]
	return ok
}

// normalizeHost strips the port, IPv6 brackets and a trailing dot and
// lower-cases the result.
func normalizeHost(hostport string) string {
	host := strings.TrimSpace(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Error: message, Code: code})
}

func writeThrottled(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	writeError(w, http.StatusTooManyRequests, "too_many_attempts", "too many failed sign-in attempts; wait a minute")
}

// decodeJSON reads exactly one JSON object from the (already size-limited)
// body into dst and rejects unknown fields and trailing data.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body too large")
		case errors.Is(err, io.EOF):
			writeError(w, http.StatusBadRequest, "invalid_json", "request body is empty; send a JSON object")
		default:
			writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body: "+err.Error())
		}
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "unexpected data after the JSON object")
		return false
	}
	return true
}

// NewHTTPServer wraps handler in an http.Server with conservative timeouts.
// The API is plain request/response polling (no streaming), so a full write
// timeout is safe.
func NewHTTPServer(addr string, handler http.Handler, errorLog *log.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          errorLog,
	}
}
