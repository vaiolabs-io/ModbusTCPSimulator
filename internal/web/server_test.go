package web

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modbustcpipserver/internal/app"
	"modbustcpipserver/internal/modbus"
)

const testToken = "test-token-0123456789abcdef"

type fixture struct {
	t      *testing.T
	root   string
	rt     *app.Runtime
	web    *Server
	server *httptest.Server
	client *http.Client
}

// newFixture builds a config root with two valid profiles (one in a
// subdirectory) and one invalid file, and serves the API over httptest.
func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	root := filepath.Join(t.TempDir(), "configs")
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	alpha := modbus.DefaultMS300Config()
	alpha.Name = "Alpha Drive"
	alpha.Port = freePort(t)
	if err := modbus.SaveConfig(filepath.Join(root, "alpha_c.json"), alpha); err != nil {
		t.Fatal(err)
	}
	beta := modbus.DefaultMS300Config()
	beta.Name = "Beta <script>alert(1)</script>"
	beta.Port = freePort(t)
	if err := modbus.SaveConfig(filepath.Join(root, "sub", "beta_c.json"), beta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "broken_c.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A perfectly valid profile outside the root; nothing may ever select it.
	outside := modbus.DefaultMS300Config()
	outside.Name = "Outside"
	if err := modbus.SaveConfig(filepath.Join(filepath.Dir(root), "outside_c.json"), outside); err != nil {
		t.Fatal(err)
	}

	rt := app.NewRuntime(root)
	if _, err := rt.Discover(); err != nil {
		t.Fatal(err)
	}
	web, err := New(rt, opts)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(web.Handler())
	t.Cleanup(func() {
		_ = web.Stop()
		server.Close()
	})
	return &fixture{t: t, root: root, rt: rt, web: web, server: server, client: server.Client()}
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

type reqOpt func(*http.Request)

func withHeader(key, value string) reqOpt {
	return func(r *http.Request) {
		if value == "" {
			r.Header.Del(key)
			return
		}
		r.Header.Set(key, value)
	}
}

func withHost(host string) reqOpt {
	return func(r *http.Request) { r.Host = host }
}

// do sends a request. A non-nil body is sent as JSON; a string body is sent
// verbatim. POSTs get a JSON content type unless an option overrides it.
func (f *fixture) do(method, path string, body any, opts ...reqOpt) (*http.Response, []byte) {
	f.t.Helper()
	var reader io.Reader
	switch value := body.(type) {
	case nil:
		if method != http.MethodGet {
			reader = strings.NewReader("{}")
		}
	case string:
		reader = strings.NewReader(value)
	default:
		data, err := json.Marshal(value)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, f.server.URL+path, reader)
	if err != nil {
		f.t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, opt := range opts {
		opt(req)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp, data
}

func (f *fixture) expect(status int, code string, resp *http.Response, body []byte) {
	f.t.Helper()
	if resp.StatusCode != status {
		f.t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, status, body)
	}
	if code == "" {
		return
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		f.t.Fatalf("error content type = %q, want JSON", ct)
	}
	var parsed errorBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		f.t.Fatalf("error body is not JSON: %s", body)
	}
	if parsed.Code != code || parsed.Error == "" {
		f.t.Fatalf("error = %+v, want code %q", parsed, code)
	}
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %T: %v; body: %s", out, err, body)
	}
	return out
}

func TestProfilesListSelectAndDetails(t *testing.T) {
	f := newFixture(t, Options{})

	resp, body := f.do("GET", "/api/profiles", nil)
	f.expect(200, "", resp, body)
	list := decode[profilesResponse](t, body)
	if len(list.Valid) != 2 || list.Valid[0].ID != "alpha_c.json" || list.Valid[1].ID != "sub/beta_c.json" {
		t.Fatalf("valid = %+v", list.Valid)
	}
	if len(list.Invalid) != 1 || list.Invalid[0].ID != "broken_c.json" || list.Invalid[0].Error == "" {
		t.Fatalf("invalid = %+v", list.Invalid)
	}
	if list.Selected != "alpha_c.json" || list.Running {
		t.Fatalf("selected = %q running = %v", list.Selected, list.Running)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("API responses must not be cached")
	}

	resp, body = f.do("POST", "/api/profiles/select", map[string]string{"id": "sub/beta_c.json"})
	f.expect(200, "", resp, body)
	profile := decode[profileResponse](t, body)
	if profile.ID != "sub/beta_c.json" || profile.Name != "Beta <script>alert(1)</script>" {
		t.Fatalf("profile = %+v", profile)
	}
	if len(profile.Blocks) != 4 || profile.Blocks[2].Block != "holding_registers" || profile.Blocks[2].Kind != "register" {
		t.Fatalf("blocks = %+v", profile.Blocks)
	}
	for _, block := range profile.Blocks {
		if len(block.Descriptions) != block.Count {
			t.Fatalf("block %s: %d descriptions for %d values", block.Block, len(block.Descriptions), block.Count)
		}
	}

	resp, body = f.do("GET", "/api/profile", nil)
	f.expect(200, "", resp, body)
	if got := decode[profileResponse](t, body).ID; got != "sub/beta_c.json" {
		t.Fatalf("selected profile = %q", got)
	}
}

func TestSelectRejectsPathsOutsideDiscovery(t *testing.T) {
	f := newFixture(t, Options{})
	outside := filepath.Join(filepath.Dir(f.root), "outside_c.json")

	for _, id := range []string{
		"../outside_c.json",
		"sub/../../outside_c.json",
		outside,
		"./alpha_c.json",
		"sub/../alpha_c.json",
		"sub\\beta_c.json",
		"alpha_c.json\x00",
		"/etc/passwd",
		"nope_c.json",
	} {
		resp, body := f.do("POST", "/api/profiles/select", map[string]string{"id": id})
		f.expect(404, "unknown_profile", resp, body)
	}
	resp, body := f.do("POST", "/api/profiles/select", map[string]string{"id": ""})
	f.expect(400, "invalid_profile", resp, body)

	if path, cfg, _ := f.rt.SelectedConfig(); path != filepath.Join(f.root, "alpha_c.json") || cfg.Name != "Alpha Drive" {
		t.Fatalf("selection changed to %s (%s)", path, cfg.Name)
	}
}

func TestWriteValidation(t *testing.T) {
	f := newFixture(t, Options{})

	cases := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"unknown block", `{"block":"Holding Registers","address":8192,"value":1}`, 400, "invalid_block"},
		{"missing block", `{"address":8192,"value":1}`, 400, "invalid_block"},
		{"missing address", `{"block":"holding_registers","value":1}`, 400, "invalid_address"},
		{"negative address", `{"block":"holding_registers","address":-1,"value":1}`, 400, "invalid_address"},
		{"address too big", `{"block":"holding_registers","address":65536,"value":1}`, 400, "invalid_address"},
		{"fractional address", `{"block":"holding_registers","address":1.5,"value":1}`, 400, "invalid_json"},
		{"address outside block", `{"block":"holding_registers","address":1,"value":1}`, 400, "address_out_of_range"},
		{"address past block end", `{"block":"holding_registers","address":8195,"value":1}`, 400, "address_out_of_range"},
		{"missing value", `{"block":"holding_registers","address":8192}`, 400, "invalid_value"},
		{"value too big", `{"block":"holding_registers","address":8192,"value":65536}`, 400, "invalid_value"},
		{"negative value", `{"block":"holding_registers","address":8192,"value":-1}`, 400, "invalid_value"},
		{"fractional value", `{"block":"holding_registers","address":8192,"value":1.5}`, 400, "invalid_value"},
		{"string value", `{"block":"holding_registers","address":8192,"value":"12"}`, 400, "invalid_value"},
		{"bool for register", `{"block":"input_registers","address":8448,"value":true}`, 400, "invalid_value"},
		{"number for coil", `{"block":"coils","address":0,"value":1}`, 400, "invalid_value"},
		{"unknown field", `{"block":"coils","address":0,"value":true,"path":"/etc"}`, 400, "invalid_json"},
		{"trailing data", `{"block":"coils","address":0,"value":true}{}`, 400, "invalid_json"},
		{"not json", `block=coils`, 400, "invalid_json"},
		{"empty body", ``, 400, "invalid_json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := f.do("POST", "/api/registers", tc.body)
			f.expect(tc.status, tc.code, resp, body)
		})
	}

	// Valid writes while stopped are kept in the selected profile.
	resp, body := f.do("POST", "/api/registers", `{"block":"holding_registers","address":8194,"value":65535}`)
	f.expect(200, "", resp, body)
	resp, body = f.do("POST", "/api/registers", `{"block":"coils","address":3,"value":true}`)
	f.expect(200, "", resp, body)
	resp, body = f.do("POST", "/api/registers", `{"block":"discrete_inputs","address":0,"value":true}`)
	f.expect(200, "", resp, body)

	resp, body = f.do("GET", "/api/state", nil)
	f.expect(200, "", resp, body)
	var state struct {
		Blocks []struct {
			Block  string            `json:"block"`
			Start  int               `json:"start_address"`
			Values []json.RawMessage `json:"values"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatal(err)
	}
	if got := string(state.Blocks[2].Values[2]); got != "65535" {
		t.Fatalf("holding 8194 = %s", got)
	}
	if got := string(state.Blocks[0].Values[3]); got != "true" {
		t.Fatalf("coil 3 = %s", got)
	}
}

func TestBodySizeLimit(t *testing.T) {
	f := newFixture(t, Options{})
	huge := `{"id":"` + strings.Repeat("a", maxBodyBytes) + `"}`
	resp, body := f.do("POST", "/api/profiles/select", huge)
	f.expect(413, "body_too_large", resp, body)
}

func TestMethodsAndUnknownRoutes(t *testing.T) {
	f := newFixture(t, Options{})

	for _, path := range []string{"/api/server/start", "/api/server/stop", "/api/registers", "/api/profiles/select", "/api/profiles/rescan", "/api/endpoint", "/api/login", "/api/logout"} {
		resp, body := f.do("GET", path, nil)
		f.expect(405, "method_not_allowed", resp, body)
		if resp.Header.Get("Allow") != "POST" {
			t.Errorf("%s: Allow = %q", path, resp.Header.Get("Allow"))
		}
	}
	if f.rt.Running() {
		t.Fatal("a GET must never start the server")
	}
	resp, body := f.do("GET", "/api/nope", nil)
	f.expect(404, "not_found", resp, body)
	resp, body = f.do("GET", "/api/state?log_since=-3", nil)
	f.expect(400, "invalid_log_since", resp, body)
	resp, body = f.do("GET", "/api/state?log_since=abc", nil)
	f.expect(400, "invalid_log_since", resp, body)
}

func TestCrossOriginRequestsAreRefused(t *testing.T) {
	f := newFixture(t, Options{})
	host := strings.TrimPrefix(f.server.URL, "http://")

	refused := []struct {
		name string
		opts []reqOpt
	}{
		{"foreign origin", []reqOpt{withHeader("Origin", "http://evil.example")}},
		{"same host other port", []reqOpt{withHeader("Origin", "http://127.0.0.1:1")}},
		{"null origin", []reqOpt{withHeader("Origin", "null")}},
		{"cross-site fetch metadata", []reqOpt{withHeader("Sec-Fetch-Site", "cross-site")}},
		{"same-site fetch metadata", []reqOpt{withHeader("Sec-Fetch-Site", "same-site")}},
		{"form content type", []reqOpt{withHeader("Content-Type", "application/x-www-form-urlencoded")}},
		{"text content type", []reqOpt{withHeader("Content-Type", "text/plain")}},
		{"no content type", []reqOpt{withHeader("Content-Type", "")}},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := f.do("POST", "/api/server/start", nil, tc.opts...)
			f.expect(403, "cross_origin", resp, body)
		})
	}
	if f.rt.Running() {
		t.Fatal("a refused request started the server")
	}

	// The UI's own requests carry a matching Origin and are accepted.
	resp, body := f.do("POST", "/api/profiles/rescan", nil,
		withHeader("Origin", "http://"+host), withHeader("Sec-Fetch-Site", "same-origin"))
	f.expect(200, "", resp, body)
}

func TestHostHeaderIsValidated(t *testing.T) {
	f := newFixture(t, Options{AllowedHosts: []string{"Sim.Plant.Example"}})

	for _, host := range []string{"evil.example", "evil.example:8080", "127.0.0.1.evil.example", "localhost.evil.example"} {
		resp, body := f.do("GET", "/api/profiles", nil, withHost(host))
		f.expect(403, "host_not_allowed", resp, body)
		resp, body = f.do("GET", "/", nil, withHost(host))
		f.expect(403, "host_not_allowed", resp, body)
	}
	for _, host := range []string{"localhost:8080", "LOCALHOST", "127.0.0.1:9", "[::1]:8080", "192.168.10.20", "sim.plant.example:8443", "sim.plant.example."} {
		resp, body := f.do("GET", "/api/profiles", nil, withHost(host))
		f.expect(200, "", resp, body)
	}
}

func TestTokenIsEnforced(t *testing.T) {
	f := newFixture(t, Options{Token: testToken})

	// Open endpoints.
	resp, body := f.do("GET", "/api/health", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("GET", "/", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("GET", "/api/session", nil)
	f.expect(200, "", resp, body)
	if !strings.Contains(string(body), `"auth_required":true`) || !strings.Contains(string(body), `"authenticated":false`) {
		t.Fatalf("session = %s", body)
	}

	// Everything else needs the token.
	for _, path := range []string{"/api/profiles", "/api/profile", "/api/state", "/api/export/log", "/api/export/registers.csv"} {
		resp, body = f.do("GET", path, nil)
		f.expect(401, "unauthorized", resp, body)
	}
	for _, path := range []string{"/api/server/start", "/api/server/stop", "/api/registers", "/api/profiles/select", "/api/profiles/rescan", "/api/endpoint"} {
		resp, body = f.do("POST", path, nil)
		f.expect(401, "unauthorized", resp, body)
	}
	if f.rt.Running() {
		t.Fatal("unauthenticated request started the server")
	}

	resp, body = f.do("GET", "/api/profiles", nil, withHeader("Authorization", "Bearer wrong"))
	f.expect(401, "unauthorized", resp, body)
	resp, body = f.do("GET", "/api/profiles", nil, withHeader("Authorization", "Bearer "+testToken))
	f.expect(200, "", resp, body)

	// Browser flow: token -> session cookie.
	jar, _ := cookiejar.New(nil)
	f.client.Jar = jar
	resp, body = f.do("POST", "/api/login", map[string]string{"token": "wrong"})
	f.expect(401, "invalid_token", resp, body)
	resp, body = f.do("POST", "/api/login", map[string]string{"token": testToken})
	f.expect(200, "", resp, body)
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie = %+v", cookies)
	}
	if strings.Contains(cookies[0].Value, testToken) {
		t.Fatal("session cookie must not contain the token")
	}
	resp, body = f.do("GET", "/api/profiles", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("POST", "/api/logout", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("GET", "/api/profiles", nil)
	f.expect(401, "unauthorized", resp, body)

	// A stolen cookie value is useless after logout.
	resp, body = f.do("GET", "/api/profiles", nil, withHeader("Cookie", sessionCookie+"="+cookies[0].Value))
	f.expect(401, "unauthorized", resp, body)
}

func TestFailedSignInsAreThrottled(t *testing.T) {
	f := newFixture(t, Options{Token: testToken})

	for i := 0; i < maxFailures; i++ {
		resp, body := f.do("POST", "/api/login", map[string]string{"token": fmt.Sprintf("guess-%d", i)})
		f.expect(401, "invalid_token", resp, body)
	}
	resp, body := f.do("POST", "/api/login", map[string]string{"token": testToken})
	f.expect(429, "too_many_attempts", resp, body)
	resp, body = f.do("GET", "/api/profiles", nil, withHeader("Authorization", "Bearer "+testToken))
	f.expect(429, "too_many_attempts", resp, body)

	// The window slides: a minute later the right token works again.
	f.web.auth.mu.Lock()
	f.web.auth.now = func() time.Time { return time.Now().Add(failureWindow + time.Second) }
	f.web.auth.mu.Unlock()
	resp, body = f.do("POST", "/api/login", map[string]string{"token": testToken})
	f.expect(200, "", resp, body)
}

func TestStaticAssetsAndSecurityHeaders(t *testing.T) {
	f := newFixture(t, Options{})

	resp, body := f.do("GET", "/", nil)
	f.expect(200, "", resp, body)
	if !strings.Contains(string(body), "<title>Modbus TCP Simulator</title>") {
		t.Fatalf("index.html not served")
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Errorf("missing hardening headers: %v", resp.Header)
	}
	// The page must work air-gapped: no absolute URLs to other hosts.
	for _, name := range []string{"/", "/static/app.js", "/static/app.css"} {
		resp, body = f.do("GET", name, nil)
		f.expect(200, "", resp, body)
		if strings.Contains(string(body), "http://") || strings.Contains(string(body), "https://") || strings.Contains(string(body), "innerHTML") {
			t.Errorf("%s references an external URL or uses innerHTML", name)
		}
	}
	resp, body = f.do("GET", "/static/../server.go", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("static traversal status = %d", resp.StatusCode)
	}
	resp, body = f.do("GET", "/nope", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("unknown page status = %d", resp.StatusCode)
	}
}

func TestEndpointValidation(t *testing.T) {
	f := newFixture(t, Options{})
	cases := []struct {
		body string
		code string
	}{
		{`{"listen_address":"example.com","port":5020}`, "invalid_address"},
		{`{"listen_address":"","port":5020}`, "invalid_address"},
		{`{"listen_address":"127.0.0.1"}`, "invalid_port"},
		{`{"listen_address":"127.0.0.1","port":0}`, "invalid_port"},
		{`{"listen_address":"127.0.0.1","port":65536}`, "invalid_port"},
		{`{"listen_address":"127.0.0.1","port":"502"}`, "invalid_json"},
	}
	for _, tc := range cases {
		resp, body := f.do("POST", "/api/endpoint", tc.body)
		f.expect(400, tc.code, resp, body)
	}
}

// modbusRequest sends one Modbus TCP frame and returns the response PDU.
func modbusRequest(t *testing.T, conn net.Conn, tx uint16, unit byte, pdu []byte) []byte {
	t.Helper()
	frame := make([]byte, 7+len(pdu))
	binary.BigEndian.PutUint16(frame[0:], tx)
	binary.BigEndian.PutUint16(frame[4:], uint16(len(pdu)+1))
	frame[6] = unit
	copy(frame[7:], pdu)
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 7)
	if _, err := io.ReadFull(conn, header); err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint16(header[0:]); got != tx {
		t.Fatalf("transaction id = %d, want %d", got, tx)
	}
	out := make([]byte, binary.BigEndian.Uint16(header[4:])-1)
	if _, err := io.ReadFull(conn, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStartServeModbusAndStop(t *testing.T) {
	f := newFixture(t, Options{})
	port := freePort(t)

	resp, body := f.do("POST", "/api/endpoint", map[string]any{"listen_address": "127.0.0.1", "port": port})
	f.expect(200, "", resp, body)
	if got := decode[profileResponse](t, body); got.Port != port {
		t.Fatalf("endpoint override not applied: %+v", got)
	}

	resp, body = f.do("POST", "/api/server/start", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("POST", "/api/server/start", nil)
	f.expect(409, "server_running", resp, body)
	resp, body = f.do("POST", "/api/profiles/select", map[string]string{"id": "sub/beta_c.json"})
	f.expect(409, "server_running", resp, body)
	resp, body = f.do("POST", "/api/endpoint", map[string]any{"listen_address": "127.0.0.1", "port": port})
	f.expect(409, "server_running", resp, body)

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 3*time.Second)
	if err != nil {
		t.Fatalf("modbus listener is not up after start returned: %v", err)
	}
	defer conn.Close()

	// Operator write through the API is visible to a Modbus client.
	resp, body = f.do("POST", "/api/registers", `{"block":"holding_registers","address":8194,"value":4660}`)
	f.expect(200, "", resp, body)
	pdu := modbusRequest(t, conn, 1, 1, []byte{0x03, 0x20, 0x02, 0x00, 0x01})
	if !bytes.Equal(pdu, []byte{0x03, 0x02, 0x12, 0x34}) {
		t.Fatalf("read holding 8194 = % X", pdu)
	}

	// Modbus client write (FC06) is visible through the API.
	pdu = modbusRequest(t, conn, 2, 1, []byte{0x06, 0x20, 0x02, 0xBE, 0xEF})
	if !bytes.Equal(pdu, []byte{0x06, 0x20, 0x02, 0xBE, 0xEF}) {
		t.Fatalf("write single register echo = % X", pdu)
	}
	resp, body = f.do("GET", "/api/state", nil)
	f.expect(200, "", resp, body)
	var state struct {
		Running bool        `json:"running"`
		Traffic trafficInfo `json:"traffic"`
		Blocks  []struct {
			Block  string            `json:"block"`
			Values []json.RawMessage `json:"values"`
		} `json:"blocks"`
		Log logInfo `json:"log"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatal(err)
	}
	if !state.Running || string(state.Blocks[2].Values[2]) != "48879" {
		t.Fatalf("running = %v, holding 8194 = %s", state.Running, state.Blocks[2].Values[2])
	}
	if state.Traffic.StartedAt == nil || state.Traffic.TotalMessagesIn != 2 || state.Traffic.TotalMessagesOut != 2 ||
		state.Traffic.ActiveClients != 1 || len(state.Traffic.Connections) != 1 || state.Traffic.Connections[0].LastFunction != 0x06 {
		t.Fatalf("traffic = %+v", state.Traffic)
	}
	if len(state.Log.Lines) == 0 || state.Log.Next != len(state.Log.Lines) {
		t.Fatalf("log = %+v", state.Log)
	}

	// Incremental log: nothing new since the returned offset.
	resp, body = f.do("GET", fmt.Sprintf("/api/state?log_since=%d", state.Log.Next), nil)
	f.expect(200, "", resp, body)
	if next := decode[stateResponse](t, body).Log; len(next.Lines) != 0 || next.Reset {
		t.Fatalf("incremental log = %+v", next)
	}
	// An offset from a previous process is reset rather than trusted.
	resp, body = f.do("GET", "/api/state?log_since=999999", nil)
	f.expect(200, "", resp, body)
	if next := decode[stateResponse](t, body).Log; !next.Reset || len(next.Lines) == 0 {
		t.Fatalf("stale offset log = %+v", next)
	}

	resp, body = f.do("GET", "/api/export/log", nil)
	f.expect(200, "", resp, body)
	if !strings.Contains(resp.Header.Get("Content-Disposition"), "modbus-simulator.log") || !strings.Contains(string(body), "func=0x06") {
		t.Fatalf("log export: %v\n%s", resp.Header, body)
	}

	resp, body = f.do("POST", "/api/server/stop", nil)
	f.expect(200, "", resp, body)
	resp, body = f.do("GET", "/api/state", nil)
	if decode[stateResponse](t, body).Running {
		t.Fatal("still running after stop")
	}
	resp, body = f.do("POST", "/api/server/stop", nil)
	f.expect(200, "", resp, body)
}

func TestStartReportsBindFailure(t *testing.T) {
	f := newFixture(t, Options{})
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	port := occupied.Addr().(*net.TCPAddr).Port

	resp, body := f.do("POST", "/api/endpoint", map[string]any{"listen_address": "127.0.0.1", "port": port})
	f.expect(200, "", resp, body)
	resp, body = f.do("POST", "/api/server/start", nil)
	f.expect(500, "listen_failed", resp, body)

	resp, body = f.do("GET", "/api/state", nil)
	state := decode[stateResponse](t, body)
	if state.Running || !strings.Contains(state.LastError, "listen on") {
		t.Fatalf("state after failed start = running %v, error %q", state.Running, state.LastError)
	}
}

func TestRescanPicksUpNewFilesAndKeepsEndpointOverride(t *testing.T) {
	f := newFixture(t, Options{})
	port := freePort(t)
	resp, body := f.do("POST", "/api/endpoint", map[string]any{"listen_address": "127.0.0.1", "port": port})
	f.expect(200, "", resp, body)

	gamma := modbus.DefaultMS300Config()
	gamma.Name = "Gamma"
	if err := modbus.SaveConfig(filepath.Join(f.root, "gamma_c.json"), gamma); err != nil {
		t.Fatal(err)
	}
	before := decode[profilesResponse](t, mustBody(f.do("GET", "/api/profiles", nil)))
	resp, body = f.do("POST", "/api/profiles/rescan", nil)
	f.expect(200, "", resp, body)
	after := decode[profilesResponse](t, body)
	if len(after.Valid) != 3 || after.Generation <= before.Generation || after.Selected != "alpha_c.json" {
		t.Fatalf("after rescan = %+v", after)
	}
	if got := decode[profileResponse](t, mustBody(f.do("GET", "/api/profile", nil))); got.Port != port {
		t.Fatalf("endpoint override lost on rescan: port %d", got.Port)
	}

	// Removing the selected file moves the selection to a profile that exists.
	if err := os.Remove(filepath.Join(f.root, "alpha_c.json")); err != nil {
		t.Fatal(err)
	}
	resp, body = f.do("POST", "/api/profiles/rescan", nil)
	f.expect(200, "", resp, body)
	if got := decode[profilesResponse](t, body); got.Selected != "gamma_c.json" {
		t.Fatalf("selected after removal = %q", got.Selected)
	}
}

func mustBody(_ *http.Response, body []byte) []byte { return body }

func TestExportCSV(t *testing.T) {
	f := newFixture(t, Options{})
	if err := f.rt.SetRegisterValue("Holding Registers", 8192, 18); err != nil {
		t.Fatal(err)
	}
	resp, body := f.do("GET", "/api/export/registers.csv", nil)
	f.expect(200, "", resp, body)
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") || !strings.Contains(resp.Header.Get("Content-Disposition"), "register-map.csv") {
		t.Fatalf("headers = %v", resp.Header)
	}
	records, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	cfg := modbus.DefaultMS300Config().DataModel
	want := 1 + len(cfg.Coils.Values) + len(cfg.DiscreteInputs.Values) + len(cfg.HoldingRegister.Values) + len(cfg.InputRegisters.Values)
	if len(records) != want {
		t.Fatalf("csv rows = %d, want %d", len(records), want)
	}
	if strings.Join(records[0], ",") != "Block,Address,Hex,Value,Description" {
		t.Fatalf("csv header = %v", records[0])
	}
	found := false
	for _, record := range records {
		if record[0] == "Holding Registers" && record[1] == "8192" {
			found = record[2] == "0x2000" && record[3] == "18 (0x0012)"
		}
	}
	if !found {
		t.Fatalf("holding 8192 row missing or wrong")
	}
	if csvSafe("=1+1") != "'=1+1" || csvSafe("Speed") != "Speed" {
		t.Fatal("csvSafe does not neutralise formulas")
	}
}

// TestConcurrentRequests exists for the race detector: readers, writers and
// start/stop hit the runtime from many goroutines at once.
func TestConcurrentRequests(t *testing.T) {
	f := newFixture(t, Options{})
	port := freePort(t)
	resp, body := f.do("POST", "/api/endpoint", map[string]any{"listen_address": "127.0.0.1", "port": port})
	f.expect(200, "", resp, body)

	var wg sync.WaitGroup
	run := func(n int, fn func(i int)) {
		for worker := 0; worker < 4; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < n; i++ {
					fn(i)
				}
			}()
		}
	}
	get := func(path string) func(int) {
		return func(int) {
			resp, err := f.client.Get(f.server.URL + path)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Errorf("%s: status %d", path, resp.StatusCode)
			}
		}
	}
	post := func(path, body string) {
		resp, err := f.client.Post(f.server.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	run(25, get("/api/state"))
	run(25, get("/api/profile"))
	run(25, get("/api/profiles"))
	run(15, get("/api/export/registers.csv"))
	run(25, func(i int) {
		post("/api/registers", fmt.Sprintf(`{"block":"holding_registers","address":8192,"value":%d}`, i))
		post("/api/registers", fmt.Sprintf(`{"block":"coils","address":1,"value":%t}`, i%2 == 0))
	})
	run(5, func(int) { post("/api/profiles/rescan", "{}") })
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			post("/api/server/start", "{}")
			post("/api/server/stop", "{}")
		}
	}()
	wg.Wait()
}
