// Modbus TCP Simulator web UI. No dependencies, no build step.
//
// Everything that comes from the server (profile names, descriptions, log
// lines, error text) is written with textContent, never as HTML.
(function () {
  "use strict";

  const POLL_MS = 1000;
  const POLL_HIDDEN_MS = 5000;
  const MAX_LOG_LINES = 2000;
  const MAX_TABLE_ROWS = 20000;

  const $ = (id) => document.getElementById(id);

  const ui = {
    login: $("login"), loginForm: $("login-form"), loginToken: $("login-token"), loginError: $("login-error"),
    app: $("app"), band: $("band"), stateWord: $("state-word"), stateDetail: $("state-detail"),
    start: $("start"), stop: $("stop"),
    alert: $("alert"), alertText: $("alert-text"), alertClose: $("alert-close"),
    rescan: $("rescan"), profileFilterWrap: $("profile-filter-wrap"), profileFilter: $("profile-filter"),
    profileList: $("profile-list"), profileEmpty: $("profile-empty"), profileLocked: $("profile-locked"),
    invalidWrap: $("invalid-wrap"), invalidSummary: $("invalid-summary"), invalidList: $("invalid-list"),
    details: $("details"), detailsEmpty: $("details-empty"),
    endpointForm: $("endpoint-form"), endpointAddress: $("endpoint-address"), endpointPort: $("endpoint-port"),
    endpointError: $("endpoint-error"), endpointCancel: $("endpoint-cancel"),
    regBlock: $("reg-block"), regFilter: $("reg-filter"), regNonzero: $("reg-nonzero"),
    regScroll: $("reg-scroll"), regTable: $("reg-table"), regBody: $("reg-body"), regEmpty: $("reg-empty"),
    traffic: $("traffic"), trafficEmpty: $("traffic-empty"),
    connList: $("conn-list"), connEmpty: $("conn-empty"),
    logView: $("log-view"), logEmpty: $("log-empty"), logFollow: $("log-follow"), logSkipped: $("log-skipped"),
    status: $("status"), configRoot: $("config-root"), version: $("version"), logout: $("logout"),
  };

  const state = {
    authRequired: false,
    profiles: null,      // /api/profiles response
    profile: null,       // /api/profile response
    generation: 0,
    running: false,
    lastError: "",
    shownError: "",
    offline: false,
    busy: false,         // an action request is in flight
    logNext: 0,
    rows: new Map(),     // "block:address" -> row record
    groups: [],          // [{ tr, rows: [] }]
    totalRows: 0,
    primed: false,       // first value fill done, so later changes may flash
    pollTimer: 0,
    polling: false,
  };

  const reducedMotion = window.matchMedia("(prefers-reduced-motion: reduce)");

  // ---- HTTP -------------------------------------------------------------

  class ApiError extends Error {
    constructor(message, status, code) {
      super(message);
      this.status = status;
      this.code = code;
    }
  }

  async function api(method, path, body) {
    const options = { method, credentials: "same-origin", headers: { Accept: "application/json" } };
    if (method !== "GET") {
      options.headers["Content-Type"] = "application/json";
      options.body = JSON.stringify(body === undefined ? {} : body);
    }
    let response;
    try {
      response = await fetch(path, options);
    } catch (err) {
      throw new ApiError("Cannot reach the simulator. Check that it is still running.", 0, "network");
    }
    let data = null;
    try {
      data = await response.json();
    } catch (err) {
      data = null;
    }
    if (!response.ok) {
      const message = data && data.error ? data.error : "Request failed (" + response.status + ")";
      const error = new ApiError(message, response.status, data && data.code);
      if (response.status === 401 && path !== "/api/login") {
        showLogin();
      }
      throw error;
    }
    return data;
  }

  // ---- Small helpers ----------------------------------------------------

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  function hex4(value) {
    return "0x" + value.toString(16).toUpperCase().padStart(4, "0");
  }

  function formatBytes(value) {
    if (value >= 1024 * 1024) return (value / (1024 * 1024)).toFixed(2) + " MB";
    if (value >= 1024) return (value / 1024).toFixed(2) + " KB";
    return Math.round(value) + " B";
  }

  function formatTime(iso) {
    const date = new Date(iso);
    return isNaN(date) ? "" : date.toLocaleTimeString();
  }

  function formatDateTime(iso) {
    const date = new Date(iso);
    return isNaN(date) ? "" : date.toLocaleString();
  }

  function setStatus(message) {
    ui.status.textContent = message;
  }

  function showAlert(message) {
    ui.alertText.textContent = message;
    ui.alert.hidden = false;
  }

  function hideAlert() {
    ui.alert.hidden = true;
  }

  function endpointOf(profile) {
    const host = profile.listen_address.includes(":") ? "[" + profile.listen_address + "]" : profile.listen_address;
    return host + ":" + profile.port;
  }

  // ---- Sign-in ----------------------------------------------------------

  function showLogin() {
    stopPolling();
    ui.app.hidden = true;
    ui.login.hidden = false;
    ui.loginToken.value = "";
    ui.loginToken.focus();
  }

  ui.loginForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    ui.loginError.hidden = true;
    try {
      await api("POST", "/api/login", { token: ui.loginToken.value });
    } catch (err) {
      ui.loginError.textContent = err.message;
      ui.loginError.hidden = false;
      ui.loginToken.select();
      return;
    }
    ui.loginToken.value = "";
    await enterApp();
  });

  ui.logout.addEventListener("click", async () => {
    try {
      await api("POST", "/api/logout");
    } catch (err) {
      // Signing out locally still makes sense if the server is unreachable.
    }
    showLogin();
  });

  // ---- State band -------------------------------------------------------

  function renderBand() {
    const profile = state.profile && state.profile.id !== undefined && state.profile.name ? state.profile : null;
    let mode = "stopped";
    let word = "Stopped";
    if (state.offline) {
      mode = "offline";
      word = "No connection";
    } else if (state.running) {
      mode = "running";
      word = "Running";
    } else if (state.lastError) {
      mode = "fault";
      word = "Stopped after an error";
    }
    ui.band.dataset.state = mode;
    ui.stateWord.textContent = word;

    ui.stateDetail.textContent = "";
    if (state.offline) {
      ui.stateDetail.textContent = "The simulator at " + location.host + " is not answering. Retrying.";
    } else if (!profile) {
      ui.stateDetail.textContent = "No profile selected.";
    } else {
      const units = profile.unit_ids.length ? ", unit " + profile.unit_ids.join(", ") : ", any unit";
      ui.stateDetail.append(
        profile.name + (state.running ? " is listening on " : " will listen on "),
        el("span", "endpoint", endpointOf(profile)),
        units
      );
    }

    const canAct = !state.offline && !state.busy;
    ui.start.disabled = !canAct || state.running || !profile;
    ui.stop.disabled = !canAct || !state.running;
    ui.rescan.disabled = !canAct;
    document.title = (state.running ? "Running" : "Stopped") + " - Modbus TCP Simulator";
  }

  async function runAction(work) {
    if (state.busy) return;
    state.busy = true;
    renderBand();
    try {
      await work();
    } catch (err) {
      if (err.status !== 401) showAlert(err.message);
      setStatus(err.message);
    } finally {
      state.busy = false;
      renderBand();
    }
  }

  ui.start.addEventListener("click", () => runAction(async () => {
    hideAlert();
    try {
      await api("POST", "/api/server/start");
      setStatus("Server running");
    } finally {
      await refreshNow();
    }
  }));

  ui.stop.addEventListener("click", () => runAction(async () => {
    try {
      await api("POST", "/api/server/stop");
      hideAlert();
      setStatus("Server stopped");
    } finally {
      await refreshNow();
    }
  }));

  ui.alertClose.addEventListener("click", hideAlert);

  // ---- Profiles ---------------------------------------------------------

  function renderProfiles() {
    const data = state.profiles;
    ui.profileList.textContent = "";
    if (!data) return;

    ui.configRoot.textContent = "Profiles from " + data.config_root;
    ui.profileFilterWrap.hidden = data.valid.length <= 8;
    const needle = ui.profileFilterWrap.hidden ? "" : ui.profileFilter.value.trim().toLowerCase();
    const running = state.running;

    let shown = 0;
    for (const item of data.valid) {
      const haystack = (item.name + " " + item.device_type + " " + item.id).toLowerCase();
      if (needle && !haystack.includes(needle)) continue;
      shown++;
      const isSelected = item.id === data.selected;
      const button = el("button", "profile");
      button.type = "button";
      button.dataset.id = item.id;
      if (isSelected) button.setAttribute("aria-current", "true");
      button.disabled = running && !isSelected;
      button.append(
        el("span", "profile-name", item.name),
        // The selected profile may carry a session endpoint override.
        el("span", "profile-meta", item.device_type + ", " + endpointOf(isSelected && state.profile && state.profile.name ? state.profile : item)),
        el("span", "profile-path", item.id)
      );
      const li = el("li");
      li.append(button);
      ui.profileList.append(li);
    }

    ui.profileEmpty.hidden = shown > 0;
    if (shown === 0) {
      ui.profileEmpty.textContent = data.valid.length === 0
        ? "No profiles found. Put *_c.json files in the profile folder, then rescan."
        : "No profile matches the filter.";
    }
    ui.profileLocked.hidden = !(running && data.valid.length > 1);

    ui.invalidList.textContent = "";
    ui.invalidWrap.hidden = data.invalid.length === 0;
    if (data.invalid.length > 0) {
      ui.invalidSummary.textContent = data.invalid.length === 1
        ? "1 file could not be loaded"
        : data.invalid.length + " files could not be loaded";
      for (const item of data.invalid) {
        const li = el("li");
        li.append(el("span", "invalid-path", item.id), el("span", "invalid-error", item.error));
        ui.invalidList.append(li);
      }
    }
  }

  ui.profileList.addEventListener("click", (event) => {
    const button = event.target.closest("button.profile");
    if (!button || button.disabled || button.getAttribute("aria-current") === "true") return;
    const id = button.dataset.id;
    runAction(async () => {
      await api("POST", "/api/profiles/select", { id });
      hideAlert();
      await loadAll();
      setStatus("Selected " + id);
      const again = ui.profileList.querySelector('button[aria-current="true"]');
      if (again) again.focus();
    });
  });

  // Keeps the selected profile in view inside the list without moving the page.
  function revealSelectedProfile() {
    const current = ui.profileList.querySelector('button[aria-current="true"]');
    if (!current) return;
    const list = ui.profileList;
    const top = current.offsetTop - list.offsetTop;
    if (top < list.scrollTop || top + current.offsetHeight > list.scrollTop + list.clientHeight) {
      list.scrollTop = Math.max(0, top - 8);
    }
  }

  window.addEventListener("resize", revealSelectedProfile);
  ui.profileFilter.addEventListener("input", renderProfiles);

  ui.rescan.addEventListener("click", () => runAction(async () => {
    const data = await api("POST", "/api/profiles/rescan");
    await loadAll();
    let message = "Found " + data.valid.length + (data.valid.length === 1 ? " profile" : " profiles");
    if (data.invalid.length) message += ", " + data.invalid.length + " could not be loaded";
    setStatus(message);
  }));

  // ---- Profile details --------------------------------------------------

  function renderDetails() {
    const profile = state.profile;
    ui.details.textContent = "";
    const has = !!(profile && profile.name);
    ui.detailsEmpty.hidden = has;
    ui.details.hidden = !has;
    if (!has) {
      ui.endpointForm.hidden = true;
      return;
    }

    const add = (label, value, mono) => {
      const dd = el("dd", mono ? "mono" : "", value);
      ui.details.append(el("dt", "", label), dd);
      return dd;
    };
    add("File", profile.id || "(no longer in the profile folder)", true);
    add("Name", profile.name);
    add("Device type", profile.device_type);
    add("Profile", profile.device_profile);
    const endpoint = add("Endpoint", endpointOf(profile), true);
    if (!state.running) {
      const change = el("button", "btn btn-small", "Change");
      change.type = "button";
      change.id = "endpoint-change";
      change.addEventListener("click", openEndpointForm);
      endpoint.classList.add("with-action");
      endpoint.textContent = "";
      endpoint.append(el("span", "", endpointOf(profile)), change);
    }
    add("Unit IDs", profile.unit_ids.length ? profile.unit_ids.join(", ") : "any");
    add("Protocol", profile.protocol);
    add("Data bits", String(profile.data_bits));
    add("Parity", profile.parity);
    add("Stop bits", String(profile.stop_bits));
    add("Max clients", String(profile.max_clients));
    add("Idle timeout", profile.idle_timeout_ms + " ms");

    if (state.running) ui.endpointForm.hidden = true;
  }

  function openEndpointForm() {
    ui.endpointAddress.value = state.profile.listen_address;
    ui.endpointPort.value = state.profile.port;
    ui.endpointError.hidden = true;
    ui.endpointForm.hidden = false;
    ui.endpointAddress.focus();
    ui.endpointAddress.select();
  }

  ui.endpointCancel.addEventListener("click", () => {
    ui.endpointForm.hidden = true;
    const change = $("endpoint-change");
    if (change) change.focus();
  });

  ui.endpointForm.addEventListener("keydown", (event) => {
    if (event.key === "Escape") ui.endpointCancel.click();
  });

  ui.endpointForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    ui.endpointError.hidden = true;
    const port = Number(ui.endpointPort.value);
    if (!Number.isInteger(port) || port < 1 || port > 65535) {
      ui.endpointError.textContent = "Port must be a whole number from 1 to 65535.";
      ui.endpointError.hidden = false;
      return;
    }
    try {
      await api("POST", "/api/endpoint", { listen_address: ui.endpointAddress.value.trim(), port });
    } catch (err) {
      ui.endpointError.textContent = err.message;
      ui.endpointError.hidden = false;
      return;
    }
    ui.endpointForm.hidden = true;
    hideAlert();
    await loadAll();
    setStatus("Endpoint set to " + endpointOf(state.profile));
    const change = $("endpoint-change");
    if (change) change.focus();
  });

  // ---- Register table ---------------------------------------------------

  function buildRegisterTable() {
    const profile = state.profile;
    state.rows = new Map();
    state.groups = [];
    state.totalRows = 0;
    state.primed = false;
    ui.regBody.textContent = "";

    const previousBlock = ui.regBlock.value || "all";
    ui.regBlock.textContent = "";
    const blocks = profile && profile.blocks ? profile.blocks : [];
    let total = 0;
    for (const block of blocks) total += block.count;
    const all = el("option", "", "All blocks (" + total + ")");
    all.value = "all";
    ui.regBlock.append(all);

    const fragment = document.createDocumentFragment();
    let rendered = 0;
    for (const block of blocks) {
      const option = el("option", "", block.name + " (" + block.count + ")");
      option.value = block.block;
      option.disabled = block.count === 0;
      ui.regBlock.append(option);
      if (block.count === 0) continue;

      const groupRow = el("tr", "group");
      const groupCell = el("th");
      groupCell.colSpan = 4;
      groupCell.scope = "colgroup";
      const last = block.start_address + block.count - 1;
      groupCell.append(block.name, el("span", "group-count", block.count + " from " + block.start_address + " to " + last));
      groupRow.append(groupCell);
      fragment.append(groupRow);
      const group = { tr: groupRow, block: block.block, rows: [] };
      state.groups.push(group);

      for (let i = 0; i < block.count && rendered < MAX_TABLE_ROWS; i++, rendered++) {
        const address = block.start_address + i;
        const description = block.descriptions[i] || "";
        const tr = el("tr");
        const valueCell = el("td", "col-value");
        const control = block.kind === "bool" ? makeBoolControl(block, address, description) : makeRegisterControl(block, address, description);
        valueCell.append(control);
        tr.append(
          el("td", "col-addr", String(address)),
          el("td", "col-hex", hex4(address)),
          valueCell,
          el("td", "col-desc", description)
        );
        fragment.append(tr);
        const row = {
          tr, valueCell, control, block: block.block, blockName: block.name, kind: block.kind, address,
          value: null, editing: false,
          search: (address + " " + hex4(address) + " " + description).toLowerCase(),
        };
        control.rowRef = row;
        state.rows.set(block.block + ":" + address, row);
        group.rows.push(row);
      }
    }
    ui.regBody.append(fragment);
    state.totalRows = total;

    ui.regBlock.value = [...ui.regBlock.options].some((o) => o.value === previousBlock && !o.disabled) ? previousBlock : "all";
    applyRegisterFilter();
  }

  function makeRegisterControl(block, address, description) {
    const button = el("button", "value value-register");
    button.type = "button";
    button.append(el("span", "dec", ""), el("span", "hex", ""));
    button.setAttribute("aria-label", "Edit " + block.name + " " + address + (description ? ", " + description : ""));
    return button;
  }

  function makeBoolControl(block, address, description) {
    const button = el("button", "value value-bool", "Off");
    button.type = "button";
    button.setAttribute("role", "switch");
    button.setAttribute("aria-checked", "false");
    button.setAttribute("aria-label", block.name + " " + address + (description ? ", " + description : ""));
    return button;
  }

  function paintValue(row) {
    if (row.kind === "bool") {
      row.control.textContent = row.value ? "On" : "Off";
      row.control.setAttribute("aria-checked", row.value ? "true" : "false");
    } else {
      row.control.firstChild.textContent = String(row.value);
      row.control.lastChild.textContent = hex4(row.value);
      row.control.classList.toggle("nonzero", row.value !== 0);
    }
  }

  function flash(row) {
    if (reducedMotion.matches || !row.valueCell.animate) return;
    const colour = getComputedStyle(document.documentElement).getPropertyValue("--flash").trim() || "#f3dc8a";
    row.valueCell.animate([{ backgroundColor: colour }, { backgroundColor: "transparent" }], { duration: 900, easing: "ease-out" });
  }

  // applyValues patches live values into the existing rows. It returns false
  // when the server's layout no longer matches the table, so the caller can
  // reload the profile.
  function applyValues(blocks) {
    const profile = state.profile;
    if (!profile || !profile.blocks) return true;
    let nonzeroChanged = false;
    for (const live of blocks) {
      const meta = profile.blocks.find((b) => b.block === live.block);
      const values = live.values || [];
      if (!meta || meta.start_address !== live.start_address || meta.count !== values.length) return false;
      for (let i = 0; i < values.length; i++) {
        const row = state.rows.get(live.block + ":" + (live.start_address + i));
        if (!row) break;
        const next = values[i];
        if (row.value === next) continue;
        const wasZero = !row.value;
        row.value = next;
        if (!row.editing) paintValue(row);
        if (state.primed) flash(row);
        if (wasZero !== !next) nonzeroChanged = true;
      }
    }
    const first = !state.primed;
    state.primed = true;
    if (first || (nonzeroChanged && ui.regNonzero.checked)) applyRegisterFilter();
    return true;
  }

  function applyRegisterFilter() {
    const block = ui.regBlock.value || "all";
    const needle = ui.regFilter.value.trim().toLowerCase();
    const nonzeroOnly = ui.regNonzero.checked;
    let visible = 0;
    for (const group of state.groups) {
      let groupVisible = 0;
      for (const row of group.rows) {
        const show = (block === "all" || block === row.block) &&
          (!needle || row.search.includes(needle)) &&
          (!nonzeroOnly || row.editing || !!row.value);
        row.tr.hidden = !show;
        if (show) groupVisible++;
      }
      group.tr.hidden = groupVisible === 0;
      visible += groupVisible;
    }

    ui.regTable.hidden = state.rows.size === 0;
    let message = "";
    if (!state.profile || !state.profile.name) {
      message = "Select a profile to see its registers.";
    } else if (state.rows.size === 0) {
      message = "This profile defines no coils or registers.";
    } else if (visible === 0) {
      message = "No rows match. Clear the filter to see all " + state.rows.size + " rows.";
    } else if (state.totalRows > state.rows.size) {
      message = "Showing the first " + state.rows.size + " of " + state.totalRows + " rows. Download the CSV for the full map.";
    }
    ui.regEmpty.textContent = message;
    ui.regEmpty.hidden = message === "";
  }

  ui.regBlock.addEventListener("change", applyRegisterFilter);
  ui.regFilter.addEventListener("input", applyRegisterFilter);
  ui.regNonzero.addEventListener("change", applyRegisterFilter);

  ui.regBody.addEventListener("click", (event) => {
    const control = event.target.closest("button.value");
    if (!control || !control.rowRef) return;
    const row = control.rowRef;
    if (row.kind === "bool") {
      writeValue(row, !row.value);
    } else {
      beginEdit(row);
    }
  });

  function parseRegister(text) {
    const trimmed = text.trim();
    let value;
    if (/^0x[0-9a-f]{1,4}$/i.test(trimmed)) {
      value = parseInt(trimmed.slice(2), 16);
    } else if (/^[0-9]{1,5}$/.test(trimmed)) {
      value = parseInt(trimmed, 10);
    } else {
      return null;
    }
    return value >= 0 && value <= 65535 ? value : null;
  }

  function beginEdit(row) {
    if (row.editing) return;
    row.editing = true;
    const input = el("input", "value-input");
    input.type = "text";
    input.inputMode = "text";
    input.autocomplete = "off";
    input.spellcheck = false;
    input.value = String(row.value === null ? 0 : row.value);
    input.setAttribute("aria-label", "New value for " + row.blockName + " " + row.address + ", 0 to 65535, decimal or 0x hex");

    let done = false;
    const finish = (refocus) => {
      if (done) return;
      done = true;
      row.editing = false;
      input.replaceWith(row.control);
      paintValue(row);
      if (refocus) row.control.focus();
      if (ui.regNonzero.checked) applyRegisterFilter();
    };

    input.addEventListener("keydown", async (event) => {
      if (event.key === "Escape") {
        event.preventDefault();
        finish(true);
      } else if (event.key === "Enter") {
        event.preventDefault();
        const value = parseRegister(input.value);
        if (value === null) {
          input.setAttribute("aria-invalid", "true");
          setStatus("Enter a whole number from 0 to 65535, or 0x0000 to 0xFFFF.");
          showAlert("\"" + input.value + "\" is not a valid register value. Enter 0 to 65535, or 0x0000 to 0xFFFF.");
          return;
        }
        input.disabled = true;
        const ok = await writeValue(row, value);
        if (ok) {
          finish(true);
        } else {
          input.disabled = false;
          input.setAttribute("aria-invalid", "true");
          input.focus();
        }
      }
    });
    input.addEventListener("blur", () => {
      // Leaving the field without Enter cancels, like Escape.
      if (!input.disabled) finish(false);
    });

    row.control.replaceWith(input);
    input.focus();
    input.select();
  }

  async function writeValue(row, value) {
    try {
      await api("POST", "/api/registers", { block: row.block, address: row.address, value });
    } catch (err) {
      if (err.status !== 401) showAlert(err.message);
      setStatus(err.message);
      return false;
    }
    hideAlert();
    row.value = value;
    if (!row.editing) paintValue(row);
    flash(row);
    setStatus(row.blockName + " " + row.address + " set to " + (row.kind === "bool" ? (value ? "On" : "Off") : value + " (" + hex4(value) + ")"));
    schedulePoll(50);
    return true;
  }

  // ---- Traffic ----------------------------------------------------------

  function renderTraffic(traffic) {
    const running = !!traffic.started_at;
    ui.traffic.hidden = !running;
    ui.trafficEmpty.hidden = running;
    if (running) {
      const rows = [
        ["Started", formatDateTime(traffic.started_at)],
        ["Active clients", String(traffic.active_clients)],
        ["Inbound", formatBytes(traffic.bytes_in_per_second) + "/s"],
        ["Outbound", formatBytes(traffic.bytes_out_per_second) + "/s"],
        ["Total load", formatBytes(traffic.bytes_in_per_second + traffic.bytes_out_per_second) + "/s"],
        ["Messages", traffic.messages_per_second.toFixed(2) + " msg/s"],
        ["Total bytes in", formatBytes(traffic.total_bytes_in)],
        ["Total bytes out", formatBytes(traffic.total_bytes_out)],
        ["Total messages in", String(traffic.total_messages_in)],
        ["Total messages out", String(traffic.total_messages_out)],
      ];
      if (ui.traffic.childElementCount !== rows.length * 2) {
        ui.traffic.textContent = "";
        for (const [label] of rows) ui.traffic.append(el("dt", "", label), el("dd", "", ""));
      }
      const cells = ui.traffic.querySelectorAll("dd");
      rows.forEach(([, value], index) => {
        if (cells[index].textContent !== value) cells[index].textContent = value;
      });
    }

    const connections = running ? traffic.connections : [];
    ui.connList.hidden = connections.length === 0;
    ui.connEmpty.hidden = connections.length > 0;
    ui.connList.textContent = "";
    for (const conn of connections) {
      const head = el("span", "conn-client");
      head.append(el("span", "conn-addr", conn.remote_addr), el("span", "conn-since", "since " + formatTime(conn.connected_at)));
      let stats = "In " + formatBytes(conn.bytes_in) + ", out " + formatBytes(conn.bytes_out) +
        ". Messages in " + conn.messages_in + ", out " + conn.messages_out + ".";
      if (conn.messages_in) {
        stats += " Last request: unit " + conn.last_unit_id + ", function 0x" +
          conn.last_function.toString(16).toUpperCase().padStart(2, "0") + ".";
      }
      const li = el("li");
      li.append(head, el("span", "conn-stats", stats));
      ui.connList.append(li);
    }
  }

  // ---- Log --------------------------------------------------------------

  function renderLog(log) {
    if (log.reset) {
      ui.logView.textContent = "";
    }
    if (log.skipped > 0) {
      ui.logSkipped.textContent = log.skipped + " older lines are not shown here. Download the log for everything.";
      ui.logSkipped.hidden = false;
    }
    state.logNext = log.next;
    if (!log.lines || log.lines.length === 0) {
      ui.logEmpty.hidden = ui.logView.childElementCount > 0;
      return;
    }
    const fragment = document.createDocumentFragment();
    for (const line of log.lines) {
      let cls = "log-line";
      if (/error|failed|reject|invalid|timeout/i.test(line)) cls += " is-problem";
      else if (/ operator /.test(line)) cls += " is-operator";
      fragment.append(el("div", cls, line));
    }
    ui.logView.append(fragment);
    while (ui.logView.childElementCount > MAX_LOG_LINES) {
      ui.logView.firstElementChild.remove();
    }
    ui.logEmpty.hidden = true;
    if (ui.logFollow.checked) ui.logView.scrollTop = ui.logView.scrollHeight;
  }

  ui.logFollow.addEventListener("change", () => {
    if (ui.logFollow.checked) ui.logView.scrollTop = ui.logView.scrollHeight;
  });

  // ---- Loading and polling ----------------------------------------------

  async function loadAll() {
    const [profiles, profile] = await Promise.all([api("GET", "/api/profiles"), api("GET", "/api/profile")]);
    state.profiles = profiles;
    state.profile = profile;
    state.running = profile.running;
    state.generation = Math.min(profiles.generation, profile.generation);
    ui.endpointForm.hidden = true;
    renderProfiles();
    revealSelectedProfile();
    renderDetails();
    buildRegisterTable();
    renderBand();
  }

  async function poll() {
    if (state.polling) return;
    state.polling = true;
    try {
      const data = await api("GET", "/api/state?log_since=" + state.logNext);
      const wasOffline = state.offline;
      state.offline = false;
      const runningChanged = data.running !== state.running;
      state.running = data.running;
      state.lastError = data.last_error;

      if (data.generation !== state.generation || runningChanged || wasOffline) {
        await loadAll();
      }
      if (!applyValues(data.blocks)) {
        await loadAll();
      }
      renderTraffic(data.traffic);
      renderLog(data.log);

      if (data.last_error && data.last_error !== state.shownError) {
        showAlert("The server stopped: " + data.last_error);
        setStatus("Server error: " + data.last_error);
      }
      state.shownError = data.last_error;
      renderBand();
    } catch (err) {
      if (err.status === 0) {
        state.offline = true;
        renderBand();
      }
    } finally {
      state.polling = false;
    }
  }

  function schedulePoll(delay) {
    clearTimeout(state.pollTimer);
    if (ui.app.hidden) return;
    state.pollTimer = setTimeout(async () => {
      await poll();
      schedulePoll(document.hidden ? POLL_HIDDEN_MS : POLL_MS);
    }, delay);
  }

  function stopPolling() {
    clearTimeout(state.pollTimer);
  }

  async function refreshNow() {
    await poll();
    schedulePoll(POLL_MS);
  }

  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) schedulePoll(0);
  });

  async function enterApp() {
    ui.login.hidden = true;
    ui.app.hidden = false;
    ui.logout.hidden = !state.authRequired;
    state.logNext = 0;
    ui.logView.textContent = "";
    try {
      await loadAll();
    } catch (err) {
      if (err.status === 401) return;
      state.offline = err.status === 0;
      if (!state.offline) showAlert(err.message);
      renderBand();
    }
    await poll();
    schedulePoll(POLL_MS);
  }

  async function init() {
    let session;
    try {
      session = await api("GET", "/api/session");
    } catch (err) {
      ui.app.hidden = false;
      state.offline = true;
      renderBand();
      setTimeout(init, 2000);
      return;
    }
    state.authRequired = session.auth_required;
    ui.version.textContent = session.version ? "Version " + session.version : "";
    if (session.auth_required && !session.authenticated) {
      showLogin();
    } else {
      await enterApp();
    }
  }

  init();
})();
