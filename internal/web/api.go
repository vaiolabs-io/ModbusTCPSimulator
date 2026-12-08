package web

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modbustcpipserver/internal/modbus"
)

// blockDef maps the API's block identifiers to the names app.Runtime expects.
type blockDef struct {
	ID     string
	Name   string
	IsBool bool
}

var blockDefs = []blockDef{
	{ID: "coils", Name: "Coils", IsBool: true},
	{ID: "discrete_inputs", Name: "Discrete Inputs", IsBool: true},
	{ID: "holding_registers", Name: "Holding Registers"},
	{ID: "input_registers", Name: "Input Registers"},
}

func findBlock(id string) (blockDef, bool) {
	for _, def := range blockDefs {
		if def.ID == id {
			return def, true
		}
	}
	return blockDef{}, false
}

type profileSummary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	DeviceType    string `json:"device_type"`
	DeviceProfile string `json:"device_profile"`
	ListenAddress string `json:"listen_address"`
	Port          int    `json:"port"`
	UnitIDs       []int  `json:"unit_ids"`
}

type invalidProfile struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

type profilesResponse struct {
	ConfigRoot string           `json:"config_root"`
	Selected   string           `json:"selected"`
	Running    bool             `json:"running"`
	Generation uint64           `json:"generation"`
	Valid      []profileSummary `json:"valid"`
	Invalid    []invalidProfile `json:"invalid"`
}

type blockInfo struct {
	Block        string   `json:"block"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"` // "bool" or "register"
	StartAddress int      `json:"start_address"`
	Count        int      `json:"count"`
	Descriptions []string `json:"descriptions"`
}

type profileResponse struct {
	ID            string      `json:"id"`
	Generation    uint64      `json:"generation"`
	Running       bool        `json:"running"`
	Name          string      `json:"name"`
	DeviceType    string      `json:"device_type"`
	DeviceProfile string      `json:"device_profile"`
	ListenAddress string      `json:"listen_address"`
	Port          int         `json:"port"`
	UnitIDs       []int       `json:"unit_ids"`
	Protocol      string      `json:"protocol"`
	DataBits      int         `json:"data_bits"`
	Parity        string      `json:"parity"`
	StopBits      int         `json:"stop_bits"`
	MaxClients    int         `json:"max_clients"`
	IdleTimeoutMs int         `json:"idle_timeout_ms"`
	Blocks        []blockInfo `json:"blocks"`
}

type blockValues struct {
	Block        string `json:"block"`
	StartAddress int    `json:"start_address"`
	Values       any    `json:"values"` // []bool or []uint16
}

type connectionInfo struct {
	RemoteAddr   string    `json:"remote_addr"`
	ConnectedAt  time.Time `json:"connected_at"`
	LastSeenAt   time.Time `json:"last_seen_at"`
	BytesIn      uint64    `json:"bytes_in"`
	BytesOut     uint64    `json:"bytes_out"`
	MessagesIn   uint64    `json:"messages_in"`
	MessagesOut  uint64    `json:"messages_out"`
	LastUnitID   uint8     `json:"last_unit_id"`
	LastFunction uint8     `json:"last_function"`
}

type trafficInfo struct {
	StartedAt         *time.Time       `json:"started_at"`
	ActiveClients     int              `json:"active_clients"`
	TotalBytesIn      uint64           `json:"total_bytes_in"`
	TotalBytesOut     uint64           `json:"total_bytes_out"`
	TotalMessagesIn   uint64           `json:"total_messages_in"`
	TotalMessagesOut  uint64           `json:"total_messages_out"`
	BytesInPerSecond  float64          `json:"bytes_in_per_second"`
	BytesOutPerSecond float64          `json:"bytes_out_per_second"`
	MessagesPerSecond float64          `json:"messages_per_second"`
	Connections       []connectionInfo `json:"connections"`
}

type logInfo struct {
	Lines   []string `json:"lines"`
	Next    int      `json:"next"`
	Reset   bool     `json:"reset"`   // client offset was ahead of the log; start over
	Skipped int      `json:"skipped"` // older lines left out of this response
}

type stateResponse struct {
	Running    bool          `json:"running"`
	Generation uint64        `json:"generation"`
	Selected   string        `json:"selected"`
	LastError  string        `json:"last_error"`
	Traffic    trafficInfo   `json:"traffic"`
	Blocks     []blockValues `json:"blocks"`
	Log        logInfo       `json:"log"`
}

func profileID(relPath string) string {
	return filepath.ToSlash(relPath)
}

// selectedIDLocked returns the API id of the selected profile, or "" when
// nothing is selected or the selection is no longer in the discovery result.
func (s *Server) selectedIDLocked() string {
	path, _, ok := s.rt.SelectedConfig()
	if !ok {
		return ""
	}
	for _, item := range s.rt.Discovery().Valid {
		if item.Path == path {
			return profileID(item.RelPath)
		}
	}
	return ""
}

// syncLocked folds an asynchronous server failure (for example a listener
// that died) into lastError so every client sees it, not only the first poll.
func (s *Server) syncLocked() bool {
	running, err := s.rt.SyncState()
	if err != nil {
		s.lastError = err.Error()
		s.generation++
	}
	return running
}

func (s *Server) profilesLocked() profilesResponse {
	discovery := s.rt.Discovery()
	resp := profilesResponse{
		ConfigRoot: s.rt.Root(),
		Selected:   s.selectedIDLocked(),
		Running:    s.syncLocked(),
		Generation: s.generation,
		Valid:      make([]profileSummary, 0, len(discovery.Valid)),
		Invalid:    make([]invalidProfile, 0, len(discovery.Invalid)),
	}
	for _, item := range discovery.Valid {
		resp.Valid = append(resp.Valid, profileSummary{
			ID:            profileID(item.RelPath),
			Name:          item.Config.Name,
			DeviceType:    item.Config.DeviceType,
			DeviceProfile: item.Config.DeviceProfile,
			ListenAddress: item.Config.ListenAddress,
			Port:          item.Config.Port,
			UnitIDs:       nonNilInts(item.Config.UnitIDs),
		})
	}
	for _, item := range discovery.Invalid {
		message := "unknown error"
		if item.Err != nil {
			message = item.Err.Error()
		}
		resp.Invalid = append(resp.Invalid, invalidProfile{ID: profileID(item.RelPath), Error: message})
	}
	return resp
}

func nonNilInts(values []int) []int {
	if values == nil {
		return []int{}
	}
	return values
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"auth_required": s.auth.enabled,
		"authenticated": s.auth.authorized(r),
		"version":       s.opts.Version,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !s.auth.enabled {
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
		return
	}
	if s.auth.throttled(r) {
		writeThrottled(w)
		return
	}
	if !s.auth.tokenMatches(req.Token) {
		s.auth.recordFailure(r)
		writeError(w, http.StatusUnauthorized, "invalid_token", "That access token is not correct.")
		return
	}
	id, err := s.auth.newSession()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not create a session")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    id,
		Path:     "/",
		MaxAge:   int(sessionLifetime / time.Second),
		HttpOnly: true,
		Secure:   s.opts.SecureCookies,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.endSession(r)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.opts.SecureCookies,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	resp := s.profilesLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRescan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	discovery, err := s.rt.Discover()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "scan_failed", err.Error())
		return
	}
	s.generation++

	// Reload the selected profile from disk, as the desktop GUI does on
	// refresh. A running server keeps the config it was started with.
	if !s.syncLocked() {
		path, _, _ := s.rt.SelectedConfig()
		found := false
		for _, item := range discovery.Valid {
			if item.Path == path {
				found = true
				break
			}
		}
		if !found && len(discovery.Valid) > 0 {
			path = discovery.Valid[0].Path
			found = true
		}
		if found {
			if err := s.rt.SelectConfig(path); err == nil {
				s.reapplyOverrideLocked()
			}
		}
	}
	writeJSON(w, http.StatusOK, s.profilesLocked())
}

// reapplyOverrideLocked restores a session endpoint override after the
// selected profile was reloaded, or forgets it if another profile is selected.
func (s *Server) reapplyOverrideLocked() {
	if s.override == nil {
		return
	}
	if s.override.id != s.selectedIDLocked() {
		s.override = nil
		return
	}
	if err := s.rt.SetSelectedEndpoint(s.override.listenAddress, s.override.port); err != nil {
		s.override = nil
	}
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.ID == "" {
		writeError(w, http.StatusBadRequest, "invalid_profile", "id is required")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The id is only ever compared against the discovery result; it is never
	// joined into a filesystem path, so it cannot escape the config root.
	path := ""
	for _, item := range s.rt.Discovery().Valid {
		if profileID(item.RelPath) == req.ID {
			path = item.Path
			break
		}
	}
	if path == "" {
		writeError(w, http.StatusNotFound, "unknown_profile", "no discovered profile has that id; rescan and try again")
		return
	}
	if s.syncLocked() {
		writeError(w, http.StatusConflict, "server_running", "stop the server before switching profiles")
		return
	}
	if err := s.rt.SelectConfig(path); err != nil {
		writeError(w, http.StatusNotFound, "unknown_profile", "profile is no longer available; rescan and try again")
		return
	}
	s.override = nil
	s.lastError = ""
	s.generation++
	writeJSON(w, http.StatusOK, s.profileLocked())
}

func (s *Server) profileLocked() profileResponse {
	running := s.syncLocked()
	_, selectedCfg, ok := s.rt.SelectedConfig()
	cfg, snapshot := s.rt.SnapshotData()
	if !running {
		cfg = selectedCfg
	}
	resp := profileResponse{
		Generation: s.generation,
		Running:    running,
		UnitIDs:    []int{},
		Blocks:     []blockInfo{},
	}
	if !ok {
		return resp
	}
	resp.ID = s.selectedIDLocked()
	resp.Name = cfg.Name
	resp.DeviceType = cfg.DeviceType
	resp.DeviceProfile = cfg.DeviceProfile
	resp.ListenAddress = cfg.ListenAddress
	resp.Port = cfg.Port
	resp.UnitIDs = nonNilInts(cfg.UnitIDs)
	resp.Protocol = cfg.Network.Protocol
	resp.DataBits = cfg.Network.DataBits
	resp.Parity = cfg.Network.Parity
	resp.StopBits = cfg.Network.StopBits
	resp.MaxClients = cfg.Connection.MaxClients
	resp.IdleTimeoutMs = cfg.Connection.IdleTimeoutMs

	addBool := func(def blockDef, block modbus.BoolBlock) {
		resp.Blocks = append(resp.Blocks, blockInfo{
			Block: def.ID, Name: def.Name, Kind: "bool",
			StartAddress: int(block.StartAddress), Count: len(block.Values),
			Descriptions: padDescriptions(block.Descriptions, len(block.Values)),
		})
	}
	addRegister := func(def blockDef, block modbus.RegisterBlock) {
		resp.Blocks = append(resp.Blocks, blockInfo{
			Block: def.ID, Name: def.Name, Kind: "register",
			StartAddress: int(block.StartAddress), Count: len(block.Values),
			Descriptions: padDescriptions(block.Descriptions, len(block.Values)),
		})
	}
	addBool(blockDefs[0], snapshot.Coils)
	addBool(blockDefs[1], snapshot.DiscreteInputs)
	addRegister(blockDefs[2], snapshot.Holding)
	addRegister(blockDefs[3], snapshot.Input)
	return resp
}

func padDescriptions(descriptions []string, count int) []string {
	out := make([]string, count)
	copy(out, descriptions)
	return out
}

func (s *Server) handleProfile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	resp := s.profileLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleEndpoint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ListenAddress string `json:"listen_address"`
		Port          *int   `json:"port"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	address := strings.TrimSpace(req.ListenAddress)
	if address != "localhost" && net.ParseIP(address) == nil {
		writeError(w, http.StatusBadRequest, "invalid_address", "listen_address must be an IP address such as 127.0.0.1 or 0.0.0.0")
		return
	}
	if req.Port == nil || *req.Port < 1 || *req.Port > 65535 {
		writeError(w, http.StatusBadRequest, "invalid_port", "port must be a whole number from 1 to 65535")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, _, ok := s.rt.SelectedConfig(); !ok {
		writeError(w, http.StatusConflict, "no_profile", "select a profile first")
		return
	}
	if s.syncLocked() {
		writeError(w, http.StatusConflict, "server_running", "stop the server before changing the endpoint")
		return
	}
	if err := s.rt.SetSelectedEndpoint(address, *req.Port); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_endpoint", err.Error())
		return
	}
	s.override = &endpointOverride{id: s.selectedIDLocked(), listenAddress: address, port: *req.Port}
	s.generation++
	writeJSON(w, http.StatusOK, s.profileLocked())
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if _, _, ok := s.rt.SelectedConfig(); !ok {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "no_profile", "select a profile first")
		return
	}
	if s.syncLocked() {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "server_running", "the server is already running")
		return
	}
	_, logOffset := s.rt.LogsSince(1 << 30)
	if err := s.rt.Start(); err != nil {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, "start_failed", err.Error())
		return
	}
	s.lastError = ""
	s.generation++
	s.mu.Unlock()

	// Runtime.Start returns before the listener is bound, so a bind failure
	// (port in use, privileged port) only surfaces asynchronously. Wait for
	// either the "listening" log line or the failure so the caller gets a
	// real answer.
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.Lock()
		running, err := s.rt.SyncState()
		if err != nil {
			s.lastError = err.Error()
			s.generation++
			s.mu.Unlock()
			message := err.Error()
			if strings.Contains(message, "permission denied") {
				message += ". Ports below 1024 need extra privileges; change the endpoint to a higher port."
			}
			writeError(w, http.StatusInternalServerError, "listen_failed", message)
			return
		}
		lines, _ := s.rt.LogsSince(logOffset)
		s.mu.Unlock()

		if !running {
			writeError(w, http.StatusInternalServerError, "listen_failed", "the server stopped right after starting; check the log")
			return
		}
		listening := false
		for _, line := range lines {
			if strings.Contains(line, "modbus server listening on") {
				listening = true
				break
			}
		}
		if listening || time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"running": true})
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.rt.Stop()
	s.generation++
	if err != nil {
		s.lastError = err.Error()
		writeError(w, http.StatusInternalServerError, "stop_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"running": false})
}

// Stop stops the Modbus server if it is running. It is used at shutdown and
// takes the same lock as the HTTP handlers.
func (s *Server) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rt.Stop()
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	since := 0
	if raw := r.URL.Query().Get("log_since"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			writeError(w, http.StatusBadRequest, "invalid_log_since", "log_since must be a non-negative whole number")
			return
		}
		since = value
	}

	s.mu.Lock()
	resp := stateResponse{
		Running:  s.syncLocked(),
		Selected: s.selectedIDLocked(),
	}
	resp.LastError = s.lastError
	resp.Generation = s.generation
	resp.Traffic = trafficDTO(s.rt.TrafficSnapshot())
	_, snapshot := s.rt.SnapshotData()
	_, total := s.rt.LogsSince(1 << 30)
	if since > total {
		since = 0
		resp.Log.Reset = true
	}
	if total-since > maxLogLines {
		resp.Log.Skipped = total - since - maxLogLines
		since = total - maxLogLines
	}
	lines, next := s.rt.LogsSince(since)
	s.mu.Unlock()

	resp.Log.Lines = lines
	resp.Log.Next = next
	resp.Blocks = []blockValues{
		{Block: "coils", StartAddress: int(snapshot.Coils.StartAddress), Values: snapshot.Coils.Values},
		{Block: "discrete_inputs", StartAddress: int(snapshot.DiscreteInputs.StartAddress), Values: snapshot.DiscreteInputs.Values},
		{Block: "holding_registers", StartAddress: int(snapshot.Holding.StartAddress), Values: snapshot.Holding.Values},
		{Block: "input_registers", StartAddress: int(snapshot.Input.StartAddress), Values: snapshot.Input.Values},
	}
	writeJSON(w, http.StatusOK, resp)
}

func trafficDTO(snapshot modbus.TrafficSnapshot) trafficInfo {
	info := trafficInfo{
		ActiveClients:     snapshot.ActiveClients,
		TotalBytesIn:      snapshot.TotalBytesIn,
		TotalBytesOut:     snapshot.TotalBytesOut,
		TotalMessagesIn:   snapshot.TotalMessagesIn,
		TotalMessagesOut:  snapshot.TotalMessagesOut,
		BytesInPerSecond:  snapshot.BytesInPerSecond,
		BytesOutPerSecond: snapshot.BytesOutPerSecond,
		MessagesPerSecond: snapshot.MessagesPerSecond,
		Connections:       make([]connectionInfo, 0, len(snapshot.Connections)),
	}
	if !snapshot.StartedAt.IsZero() {
		started := snapshot.StartedAt
		info.StartedAt = &started
	}
	for _, conn := range snapshot.Connections {
		info.Connections = append(info.Connections, connectionInfo(conn))
	}
	// The engine returns connections in map order; keep the list stable.
	for i := 1; i < len(info.Connections); i++ {
		for j := i; j > 0 && connLess(info.Connections[j], info.Connections[j-1]); j-- {
			info.Connections[j], info.Connections[j-1] = info.Connections[j-1], info.Connections[j]
		}
	}
	return info
}

func connLess(a, b connectionInfo) bool {
	if !a.ConnectedAt.Equal(b.ConnectedAt) {
		return a.ConnectedAt.Before(b.ConnectedAt)
	}
	return a.RemoteAddr < b.RemoteAddr
}

func (s *Server) handleWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Block   string          `json:"block"`
		Address *int            `json:"address"`
		Value   json.RawMessage `json:"value"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	def, ok := findBlock(req.Block)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_block",
			"block must be one of coils, discrete_inputs, holding_registers, input_registers")
		return
	}
	if req.Address == nil || *req.Address < 0 || *req.Address > 0xFFFF {
		writeError(w, http.StatusBadRequest, "invalid_address", "address must be a whole number from 0 to 65535")
		return
	}
	if len(req.Value) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_value", "value is required")
		return
	}
	address := uint16(*req.Address)

	var boolValue bool
	var registerValue uint16
	if def.IsBool {
		if err := json.Unmarshal(req.Value, &boolValue); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_value", "value must be true or false for "+def.ID)
			return
		}
	} else {
		var number int
		if err := json.Unmarshal(req.Value, &number); err != nil || number < 0 || number > 0xFFFF {
			writeError(w, http.StatusBadRequest, "invalid_value", "value must be a whole number from 0 to 65535 for "+def.ID)
			return
		}
		registerValue = uint16(number)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, _, ok := s.rt.SelectedConfig(); !ok {
		writeError(w, http.StatusConflict, "no_profile", "select a profile first")
		return
	}
	// Check the range here: Runtime updates its config copy before the live
	// store, so a rejected write there could leave the two out of step.
	_, snapshot := s.rt.SnapshotData()
	start, count := blockRange(snapshot, def.ID)
	if int(address) < start || int(address) >= start+count {
		message := fmt.Sprintf("address %d is outside %s", address, def.ID)
		if count == 0 {
			message = fmt.Sprintf("%s is empty in this profile", def.ID)
		} else {
			message += fmt.Sprintf(" (%d to %d)", start, start+count-1)
		}
		writeError(w, http.StatusBadRequest, "address_out_of_range", message)
		return
	}

	var err error
	if def.IsBool {
		err = s.rt.SetBoolValue(def.Name, address, boolValue)
	} else {
		err = s.rt.SetRegisterValue(def.Name, address, registerValue)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "write_failed", err.Error())
		return
	}

	resp := map[string]any{"block": def.ID, "address": int(address)}
	if def.IsBool {
		resp["value"] = boolValue
	} else {
		resp["value"] = registerValue
	}
	writeJSON(w, http.StatusOK, resp)
}

func blockRange(snapshot modbus.DataStoreSnapshot, id string) (start, count int) {
	switch id {
	case "coils":
		return int(snapshot.Coils.StartAddress), len(snapshot.Coils.Values)
	case "discrete_inputs":
		return int(snapshot.DiscreteInputs.StartAddress), len(snapshot.DiscreteInputs.Values)
	case "holding_registers":
		return int(snapshot.Holding.StartAddress), len(snapshot.Holding.Values)
	default:
		return int(snapshot.Input.StartAddress), len(snapshot.Input.Values)
	}
}

func (s *Server) handleExportLog(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	lines, _ := s.rt.LogsSince(0)
	s.mu.Unlock()

	content := strings.Join(lines, "\n")
	if content != "" {
		content += "\n"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="modbus-simulator.log"`)
	_, _ = w.Write([]byte(content))
}

// handleExportCSV writes the register map with the same columns and value
// formatting as the desktop GUI's "Export CSV".
func (s *Server) handleExportCSV(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	_, snapshot := s.rt.SnapshotData()
	s.mu.Unlock()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="register-map.csv"`)

	out := csv.NewWriter(w)
	_ = out.Write([]string{"Block", "Address", "Hex", "Value", "Description"})
	writeBools := func(name string, block modbus.BoolBlock) {
		for i, value := range block.Values {
			address := int(block.StartAddress) + i
			_ = out.Write([]string{name, strconv.Itoa(address), fmt.Sprintf("0x%04X", address),
				strconv.FormatBool(value), csvSafe(descriptionAt(block.Descriptions, i))})
		}
	}
	writeRegisters := func(name string, block modbus.RegisterBlock) {
		for i, value := range block.Values {
			address := int(block.StartAddress) + i
			_ = out.Write([]string{name, strconv.Itoa(address), fmt.Sprintf("0x%04X", address),
				fmt.Sprintf("%d (0x%04X)", value, value), csvSafe(descriptionAt(block.Descriptions, i))})
		}
	}
	writeBools("Coils", snapshot.Coils)
	writeBools("Discrete Inputs", snapshot.DiscreteInputs)
	writeRegisters("Holding Registers", snapshot.Holding)
	writeRegisters("Input Registers", snapshot.Input)
	out.Flush()
}

func descriptionAt(descriptions []string, index int) string {
	if index < 0 || index >= len(descriptions) {
		return ""
	}
	return descriptions[index]
}

// csvSafe neutralises spreadsheet formula injection: descriptions come from
// profile files, and a cell starting with one of these characters would be
// evaluated as a formula when the export is opened in a spreadsheet.
func csvSafe(text string) string {
	if text == "" {
		return text
	}
	switch text[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + text
	}
	return text
}
