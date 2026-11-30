/* Ark LoRa Radio dynamic node settings modal controller.
 * Adapts tabs and fields to the connected firmware: Meshtastic, MeshCore, or Generic LoRa / AT.
 * Every control includes a descriptive native title="..." tooltip.
 */
(function () {
  'use strict';
  var esc = window.arkEscapeHTML || function (s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c];
    });
  };

  var MT_ROLES = [
    [0, 'Client', 'Standard messaging node; relays packets only when needed'],
    [1, 'Client Mute', 'Receives and sends messages but never relays other nodes\' packets'],
    [2, 'Router', 'High-elevation infrastructure node; prioritizes relaying and disables client WiFi/BLE'],
    [3, 'Router Client (deprecated)', 'Legacy combined router and client role (use Client Base or Router Late instead)'],
    [4, 'Repeater', 'Dedicated blind packet forwarder with minimal overhead and no telemetry/NodeInfo'],
    [5, 'Tracker', 'Optimized for GPS tracking; prioritizes frequent position broadcasts and deep sleep'],
    [6, 'Sensor', 'Optimized for environmental/telemetry sensors with sleep cycles between readings'],
    [7, 'TAK', 'Integrated with ATAK / Team Awareness Kit; trims routine NodeInfo/position clutter'],
    [8, 'Client Hidden', 'Stealth client that only transmits when sending user payloads'],
    [9, 'Lost & Found', 'Asset recovery mode that beacons periodically so the device can be located'],
    [10, 'TAK Tracker', 'ATAK tracker role optimized for PLI position reporting'],
    [11, 'Router Late', 'Infrastructure relay that waits for normal clients first to avoid airtime collisions'],
    [12, 'Client Base', 'Home/attic base station that prioritizes routing for your favorited nodes']
  ];
  var MT_REBROADCAST = [
    [0, 'All', 'Rebroadcast every valid packet on your configured channels (default)'],
    [1, 'All Skip Decoding', 'Rebroadcast all packets without attempting decryption (for dedicated repeaters)'],
    [2, 'Local Only', 'Ignore packets from external bridges/MQTT and only rebroadcast local RF traffic'],
    [3, 'Known Only', 'Only rebroadcast packets from nodes already in your NodeDB'],
    [4, 'None', 'Never rebroadcast packets from other nodes'],
    [5, 'Core Portnums Only', 'Only rebroadcast core messaging, position, NodeInfo, routing, and telemetry']
  ];
  var MT_REGIONS = [
    [0, 'Unset', 'Region not configured yet — select your country/band before transmitting'],
    [1, 'US (902-928 MHz)', 'United States & Canada 915 MHz ISM band'],
    [2, 'EU 433 MHz', 'Europe 433 MHz ISM band'],
    [3, 'EU 868 MHz', 'Europe 868 MHz SRD band (10% duty cycle)'],
    [4, 'CN', 'China 470-510 MHz band'],
    [5, 'JP', 'Japan 920-923 MHz band'],
    [6, 'ANZ (915-928 MHz)', 'Australia & New Zealand 915 MHz band'],
    [7, 'KR', 'South Korea 920-923 MHz band'],
    [8, 'TW', 'Taiwan 920-925 MHz band'],
    [9, 'RU', 'Russia 868.7-869.2 MHz band'],
    [10, 'IN', 'India 865-867 MHz band'],
    [11, 'NZ 865 MHz', 'New Zealand 864-868 MHz band'],
    [12, 'TH', 'Thailand 920-925 MHz band'],
    [13, 'LoRa 2.4 GHz', 'Worldwide 2.4 GHz LoRa band (SX1280 hardware only)'],
    [14, 'UA 433 MHz', 'Ukraine 433 MHz band'],
    [15, 'UA 868 MHz', 'Ukraine 868 MHz band'],
    [16, 'MY 433 MHz', 'Malaysia 433 MHz band'],
    [17, 'MY 919 MHz', 'Malaysia 919-923 MHz band'],
    [18, 'SG 923 MHz', 'Singapore 917-925 MHz band']
  ];
  var MT_PRESETS = [
    [0, 'LongFast (default)', 'SF11 / 250 kHz — best balance of range and speed (standard public mesh)'],
    [1, 'LongSlow', 'SF12 / 125 kHz — longer range with much slower airtime'],
    [2, 'VeryLongSlow', 'SF12 / 62.5 kHz — extreme range, very slow data rate'],
    [3, 'MediumSlow', 'SF10 / 250 kHz — moderate range and higher capacity than LongFast'],
    [4, 'MediumFast', 'SF9 / 250 kHz — good balance for denser urban meshes'],
    [5, 'ShortSlow', 'SF8 / 250 kHz — shorter range, fast airtime'],
    [6, 'ShortFast', 'SF7 / 250 kHz — high speed for dense local meshes'],
    [7, 'LongModerate', 'SF11 / 125 kHz — slightly longer range than LongFast'],
    [8, 'ShortTurbo', 'SF7 / 500 kHz — fastest throughput, shortest range']
  ];
  var MT_GPS_MODES = [
    [0, 'Disabled', 'GPS receiver is turned off to save battery'],
    [1, 'Enabled', 'Actively poll GPS for live coordinates'],
    [2, 'Not Present', 'Hardware has no GPS module installed']
  ];
  var MT_BT_MODES = [
    [0, 'Random PIN', 'Generate a new random pairing PIN shown on the node screen'],
    [1, 'Fixed PIN', 'Always use the Fixed PIN configured below (good for headless nodes)'],
    [2, 'No PIN', 'Allow Bluetooth pairing without entering a PIN']
  ];
  var MT_UNITS = [
    [0, 'Metric (km, °C)', 'Show distances in meters/km and temperatures in Celsius'],
    [1, 'Imperial (mi, °F)', 'Show distances in feet/miles and temperatures in Fahrenheit']
  ];
  var MT_OLED = [
    [0, 'Auto', 'Automatically detect the OLED controller'],
    [1, 'SSD1306', 'Force SSD1306 0.96" OLED driver'],
    [2, 'SH1106', 'Force SH1106 1.3" OLED driver'],
    [3, 'SH1107', 'Force SH1107 square OLED driver']
  ];
  var MT_DISP_MODE = [
    [0, 'Default', 'Standard Meshtastic screen layout'],
    [1, 'Two Color', 'Layout tuned for yellow/blue two-tone OLED panels'],
    [2, 'Inverted', 'Invert foreground/background colors on screen'],
    [3, 'Color', 'Color TFT/IPS layout']
  ];
  var MT_CH_ROLES = [
    [0, 'Disabled', 'Channel slot is unused and ignored'],
    [1, 'Primary', 'Main channel (slot 0); determines the default LoRa frequency slot'],
    [2, 'Secondary', 'Additional encrypted channel sharing the primary radio frequency']
  ];

  var TABS_BY_PROTO = {
    meshtastic: [
      { id: 'owner', label: 'Identity', tip: 'Edit node Long Name, Short Name, and Amateur Radio license flag' },
      { id: 'device', label: 'Device', tip: 'Configure node role, rebroadcast behavior, buttons, and LED' },
      { id: 'lora', label: 'LoRa', tip: 'Configure region, modem preset, hop limit, TX power, and frequency' },
      { id: 'channels', label: 'Channels', tip: 'Configure channel slots 0-7, names, and encryption keys (PSK)' },
      { id: 'position', label: 'Position / GPS', tip: 'Configure GPS mode, smart broadcast, and fixed position' },
      { id: 'power', label: 'Power', tip: 'Configure power-saving mode, sleep timers, and battery shutdown' },
      { id: 'bluetooth', label: 'Bluetooth', tip: 'Enable/disable Bluetooth LE and set pairing PIN mode' },
      { id: 'display', label: 'Display', tip: 'Configure OLED screen timeout, carousel, orientation, and units' },
      { id: 'network', label: 'Network / WiFi', tip: 'Configure WiFi credentials, Ethernet, and NTP server' },
      { id: 'telemetry', label: 'Telemetry', tip: 'Configure device, environment, and air quality telemetry intervals' },
      { id: 'maintenance', label: 'Maintenance', tip: 'Reboot, shutdown, reset NodeDB, or factory reset the connected node' }
    ],
    meshcore: [
      { id: 'identity', label: 'Identity & GPS', tip: 'Set MeshCore advertisement name and static advert coordinates' },
      { id: 'radio', label: 'Radio Params', tip: 'Set LoRa frequency, bandwidth, spreading factor, coding rate, and TX power' },
      { id: 'channels', label: 'Channels', tip: 'Configure MeshCore channel slots 0-7 and 16-byte encryption keys' },
      { id: 'maintenance', label: 'Maintenance', tip: 'Broadcast self-advertisement or reboot the MeshCore radio' }
    ],
    generic: [
      { id: 'at_config', label: 'AT / Serial Config', tip: 'Build and send AT or CLI configuration commands to a generic LoRa module' },
      { id: 'maintenance', label: 'Maintenance', tip: 'Send reset or factory default serial commands' }
    ]
  };

  var activeTab = 'owner';
  var activeChanIdx = 0;
  var dirty = {}; // section -> true

  function getEng() { return window.ArkMesh || null; }
  function getProto() { var e = getEng(); return (e && e.state.proto) || 'meshtastic'; }

  function setStatus(msg, isErr) {
    var el = document.getElementById('ms-status');
    if (!el) return;
    el.textContent = msg || '';
    el.style.color = isErr ? 'var(--color-error)' : '';
  }

  function updateDirtyUI() {
    var keys = Object.keys(dirty);
    var btn = document.getElementById('ms-btn-save-all');
    if (btn) {
      btn.style.display = (getProto() === 'meshtastic' && keys.length > 0) ? '' : 'none';
      btn.textContent = 'Save All Modified (' + keys.length + ')';
    }
    renderTabs();
  }

  function markDirty(sec) {
    if (!sec || sec === 'maintenance' || sec === 'at_config') return;
    dirty[sec] = true;
    updateDirtyUI();
  }

  function fld(label, inputHTML, tip) {
    return '<label style="display:flex;flex-direction:column;gap:0.25rem;font-size:12.5px;" title="' + esc(tip || label) + '">' +
      '<span style="font-weight:600;">' + esc(label) + '</span>' + inputHTML + '</label>';
  }
  function chk(id, label, checked, tip, sec) {
    return '<label style="display:inline-flex;align-items:center;gap:0.45rem;font-size:13px;cursor:pointer;padding:0.25rem 0;" title="' + esc(tip || label) + '">' +
      '<input type="checkbox" id="' + esc(id) + '"' + (checked ? ' checked' : '') + ' onchange="msDirty(\'' + esc(sec) + '\')">' +
      '<span>' + esc(label) + '</span></label>';
  }
  function sel(id, opts, val, tip, sec, extraOnchange) {
    var h = '<select id="' + esc(id) + '" class="form-control" style="min-height:34px;padding:0.2rem 0.45rem;font-size:13px;" title="' + esc(tip) + '" onchange="msDirty(\'' + esc(sec) + '\');' + (extraOnchange || '') + '">';
    opts.forEach(function (o) {
      h += '<option value="' + esc(o[0]) + '"' + (o[2] ? (' title="' + esc(o[2]) + '"') : '') + (String(o[0]) === String(val) ? ' selected' : '') + '>' + esc(o[1]) + '</option>';
    });
    return h + '</select>';
  }
  function inp(id, type, val, tip, sec, extraAttrs) {
    return '<input id="' + esc(id) + '" type="' + esc(type) + '" class="form-control" style="min-height:34px;padding:0.2rem 0.5rem;font-size:13px;" value="' + esc(val == null ? '' : val) + '" title="' + esc(tip) + '" oninput="msDirty(\'' + esc(sec) + '\')" ' + (extraAttrs || '') + '>';
  }

  function valOf(id) { var e = document.getElementById(id); return e ? e.value : ''; }
  function intOf(id) { return parseInt(valOf(id), 10) || 0; }
  function numOf(id) { return parseFloat(valOf(id)) || 0; }
  function chkOf(id) { var e = document.getElementById(id); return !!(e && e.checked); }

  function renderTabs() {
    var nav = document.getElementById('ms-tab-nav');
    if (!nav) return;
    var tabs = TABS_BY_PROTO[getProto()] || TABS_BY_PROTO.meshtastic;
    if (!tabs.some(function (t) { return t.id === activeTab; })) activeTab = tabs[0].id;
    nav.innerHTML = tabs.map(function (t) {
      var active = t.id === activeTab;
      var dot = dirty[t.id] ? ' &bull;' : '';
      return '<button type="button" class="btn ' + (active ? 'btn-primary' : '') + '" style="width:100%;justify-content:flex-start;min-height:32px;padding:0.25rem 0.65rem;font-size:12.5px;text-align:left;" title="' + esc(t.tip) + '" onclick="msSelectTab(\'' + esc(t.id) + '\')">' + esc(t.label) + dot + '</button>';
    }).join('');
  }

  function renderBody() {
    var body = document.getElementById('ms-tab-body');
    var applyBtn = document.getElementById('ms-btn-apply');
    var eng = getEng();
    if (!body || !eng) return;
    var proto = getProto();
    var c = eng.state.config;
    var grid = '<div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:0.75rem;">';
    var showApply = (activeTab !== 'maintenance' && activeTab !== 'at_config');
    if (applyBtn) applyBtn.style.display = showApply ? '' : 'none';

    if (proto === 'meshtastic') {
      var mt = c.meshtastic;
      if (activeTab === 'owner') {
        var o = mt.owner || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Node Identity (Owner)</h4>' + grid +
          fld('Long Name', inp('ms-o-long', 'text', o.long_name || '', 'Full display name broadcast to the mesh (up to 39 characters)', 'owner', 'maxlength="39"'), 'Full display name') +
          fld('Short Name (4 chars)', inp('ms-o-short', 'text', o.short_name || '', 'Short 1-4 character callsign shown on node badges and maps', 'owner', 'maxlength="4"'), 'Short 4-char name') +
          '</div><div style="margin-top:0.65rem;">' +
          chk('ms-o-lic', 'Licensed Amateur Radio Operator (HAM mode — disables encryption)', !!o.is_licensed, 'Enable only if operating under an amateur radio license; disables channel encryption', 'owner') +
          '</div>';
      } else if (activeTab === 'device') {
        var d = mt.device || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Device Settings</h4>' + grid +
          fld('Node Role', sel('ms-d-role', MT_ROLES, d.role || 0, 'Controls how this node routes packets and manages power', 'device'), 'Node role') +
          fld('Rebroadcast Mode', sel('ms-d-reb', MT_REBROADCAST, d.rebroadcast_mode || 0, 'Which packets this node will rebroadcast to the mesh', 'device'), 'Rebroadcast mode') +
          fld('NodeInfo Broadcast (sec)', inp('ms-d-ni', 'number', d.node_info_broadcast_secs || 900, 'How often to announce node name/hardware/role in seconds (default 900)', 'device', 'min="0"'), 'NodeInfo interval') +
          fld('POSIX Timezone (tzdef)', inp('ms-d-tz', 'text', d.tzdef || '', 'Optional POSIX timezone string (e.g. EST5EDT,M3.2.0,M11.1.0)', 'device'), 'POSIX timezone') +
          '</div><div style="display:flex;flex-direction:column;gap:0.35rem;margin-top:0.65rem;">' +
          chk('ms-d-led', 'Disable LED Heartbeat', !!d.led_heartbeat_disabled, 'Turns off the blinking status LED on the radio board', 'device') +
          chk('ms-d-dtap', 'Double Tap as Button Press', !!d.double_tap_as_button_press, 'Treat accelerometer double-tap as a physical user button press', 'device') +
          chk('ms-d-tri', 'Disable Triple Click', !!d.disable_triple_click, 'Disable triple-clicking the user button to toggle GPS', 'device') +
          '</div>';
      } else if (activeTab === 'lora') {
        var l = mt.lora || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">LoRa Radio Configuration</h4>' + grid +
          fld('Region', sel('ms-l-reg', MT_REGIONS, l.region || 0, 'Regulatory frequency band for your country/region', 'lora'), 'LoRa region') +
          fld('Modem Preset', sel('ms-l-pre', MT_PRESETS, l.modem_preset || 0, 'Predefined Spreading Factor & Bandwidth profile (LongFast is standard)', 'lora'), 'Modem preset') +
          fld('Hop Limit (1-7)', inp('ms-l-hop', 'number', l.hop_limit != null ? l.hop_limit : 3, 'Maximum number of mesh relays a packet can traverse (default 3)', 'lora', 'min="0" max="7"'), 'Hop limit') +
          fld('TX Power (dBm, 0=max)', inp('ms-l-txp', 'number', l.tx_power || 0, 'Transmit power in dBm (0 uses regional legal maximum)', 'lora', 'min="0" max="30"'), 'TX power') +
          fld('Frequency Slot (0=auto)', inp('ms-l-ch', 'number', l.channel_num || 0, 'Hardware frequency slot number (0 derives slot from primary channel name)', 'lora', 'min="0" max="104"'), 'Frequency slot') +
          fld('Override Frequency (MHz)', inp('ms-l-ofreq', 'number', l.override_frequency || 0, 'Explicit frequency in MHz (0 uses region + slot calculation)', 'lora', 'step="0.001" min="0"'), 'Override frequency') +
          fld('Custom Bandwidth (kHz)', inp('ms-l-bw', 'number', l.bandwidth || 0, 'Manual bandwidth when Use Preset is unchecked (e.g. 125, 250, 500)', 'lora', 'min="0"'), 'Custom BW') +
          fld('Custom Spread Factor', inp('ms-l-sf', 'number', l.spread_factor || 0, 'Manual SF 7-12 when Use Preset is unchecked', 'lora', 'min="0" max="12"'), 'Custom SF') +
          fld('Custom Coding Rate', inp('ms-l-cr', 'number', l.coding_rate || 0, 'Manual CR denominator 5-8 when Use Preset is unchecked', 'lora', 'min="0" max="8"'), 'Custom CR') +
          '</div><div style="display:flex;flex-wrap:wrap;gap:1rem;margin-top:0.65rem;">' +
          chk('ms-l-usep', 'Use Modem Preset', l.use_preset !== false, 'Use the selected Modem Preset instead of manual BW/SF/CR', 'lora') +
          chk('ms-l-txen', 'TX Enabled', l.tx_enabled !== false, 'Allow the LoRa radio to transmit packets', 'lora') +
          chk('ms-l-igmq', 'Ignore MQTT', !!l.ignore_mqtt, 'Ignore packets that arrived via MQTT internet gateways', 'lora') +
          chk('ms-l-okmq', 'OK to MQTT', !!l.config_ok_to_mqtt, 'Allow MQTT gateways to uplink packets originating from this node', 'lora') +
          '</div>';
      } else if (activeTab === 'channels') {
        var ch = mt.channels[activeChanIdx] || { index: activeChanIdx, role: activeChanIdx === 0 ? 1 : 0, name: '', psk: activeChanIdx === 0 ? 'AQ==' : '', uplink_enabled: false, downlink_enabled: false };
        var slotBtns = '';
        for (var i = 0; i < 8; i++) {
          var ci = mt.channels[i];
          var lbl = 'Ch ' + i + (ci && ci.name ? (': ' + ci.name) : (i === 0 ? ' (Primary)' : ''));
          slotBtns += '<button type="button" class="btn ' + (i === activeChanIdx ? 'btn-primary' : '') + '" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Edit channel slot ' + i + '" onclick="msSelectChan(' + i + ')">' + esc(lbl) + '</button>';
        }
        body.innerHTML = '<h4 style="margin:0 0 0.5rem;">Channel Slots (0-7)</h4>' +
          '<div style="display:flex;gap:0.35rem;flex-wrap:wrap;margin-bottom:0.75rem;">' + slotBtns + '</div>' + grid +
          fld('Channel Role', sel('ms-c-role', MT_CH_ROLES, ch.role || 0, 'Primary (slot 0), Secondary (extra encrypted rooms), or Disabled', 'channels'), 'Channel role') +
          fld('Channel Name (max 12)', inp('ms-c-name', 'text', ch.name || '', 'Short channel name (leave blank on Ch 0 for default preset name)', 'channels', 'maxlength="12"'), 'Channel name') +
          '</div><div style="margin-top:0.65rem;">' +
          fld('Pre-Shared Key (Base64 PSK)', '<div style="display:flex;gap:0.4rem;flex-wrap:wrap;">' +
            '<input id="ms-c-psk" type="text" class="form-control tabular" style="flex:1;min-width:180px;min-height:34px;padding:0.2rem 0.5rem;font-size:12.5px;" value="' + esc(ch.psk || '') + '" title="Base64 encryption key (AQ== is Meshtastic default public key, 32-byte key for AES-256)" oninput="msDirty(\'channels\')">' +
            '<button type="button" class="btn" style="min-height:34px;padding:0.2rem 0.6rem;font-size:12px;" title="Generate a cryptographically random 256-bit AES key" onclick="msGenPSK(32)">Random 256-bit</button>' +
            '<button type="button" class="btn" style="min-height:34px;padding:0.2rem 0.6rem;font-size:12px;" title="Set standard Meshtastic public key (AQ==)" onclick="msSetPSK(\'AQ==\')">Default (AQ==)</button>' +
            '<button type="button" class="btn" style="min-height:34px;padding:0.2rem 0.6rem;font-size:12px;" title="Clear key to disable encryption on this channel" onclick="msSetPSK(\'\')">None</button>' +
          '</div>', 'Channel PSK') +
          '</div><div style="display:flex;gap:1rem;flex-wrap:wrap;margin-top:0.65rem;">' +
          chk('ms-c-up', 'MQTT Uplink Enabled', !!ch.uplink_enabled, 'Forward messages from this channel to MQTT', 'channels') +
          chk('ms-c-dn', 'MQTT Downlink Enabled', !!ch.downlink_enabled, 'Receive messages from MQTT onto this channel', 'channels') +
          '</div>';
      } else if (activeTab === 'position') {
        var p = mt.position || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Position &amp; GPS</h4>' + grid +
          fld('GPS Mode', sel('ms-p-mode', MT_GPS_MODES, p.gps_mode || 0, 'Enable, disable, or mark GPS hardware as not present', 'position'), 'GPS mode') +
          fld('Broadcast Interval (sec)', inp('ms-p-bcast', 'number', p.position_broadcast_secs || 900, 'Seconds between automatic position broadcasts (default 900)', 'position', 'min="0"'), 'Position broadcast interval') +
          fld('GPS Update Interval (sec)', inp('ms-p-upd', 'number', p.gps_update_interval || 120, 'How often the node polls the GPS receiver for a fix', 'position', 'min="0"'), 'GPS update interval') +
          fld('Smart Min Distance (m)', inp('ms-p-sdist', 'number', p.broadcast_smart_minimum_distance || 100, 'Minimum meters moved before Smart Position triggers an early broadcast', 'position', 'min="0"'), 'Smart min distance') +
          fld('Smart Min Interval (sec)', inp('ms-p-sint', 'number', p.broadcast_smart_minimum_interval_secs || 30, 'Minimum seconds between Smart Position broadcasts', 'position', 'min="0"'), 'Smart min interval') +
          '</div><div style="display:flex;flex-wrap:wrap;gap:1rem;margin-top:0.65rem;">' +
          chk('ms-p-smart', 'Smart Position Broadcast', !!p.position_broadcast_smart_enabled, 'Automatically send position updates when moving more than Smart Min Distance', 'position') +
          chk('ms-p-fixed', 'Fixed Position', !!p.fixed_position, 'Use last saved static coordinates instead of polling GPS', 'position') +
          '</div>';
      } else if (activeTab === 'power') {
        var pw = mt.power || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Power Management</h4>' + grid +
          fld('Battery Shutdown After (sec)', inp('ms-pw-shut', 'number', pw.on_battery_shutdown_after_secs || 0, 'Shut down after N seconds on battery power (0 = disabled)', 'power', 'min="0"'), 'Battery shutdown timeout') +
          fld('Wait Bluetooth (sec)', inp('ms-pw-bt', 'number', pw.wait_bluetooth_secs || 60, 'Seconds to keep Bluetooth active before sleeping', 'power', 'min="0"'), 'Wait Bluetooth seconds') +
          fld('Super Deep Sleep (sec)', inp('ms-pw-sds', 'number', pw.sds_secs || 0, 'Super deep sleep duration in seconds (0 = default)', 'power', 'min="0"'), 'Super deep sleep') +
          fld('Light Sleep (sec)', inp('ms-pw-ls', 'number', pw.ls_secs || 300, 'Light sleep duration in seconds on ESP32 boards', 'power', 'min="0"'), 'Light sleep') +
          fld('Min Wake (sec)', inp('ms-pw-wake', 'number', pw.min_wake_secs || 10, 'Minimum seconds to stay awake after receiving a packet', 'power', 'min="0"'), 'Min wake seconds') +
          '</div><div style="margin-top:0.65rem;">' +
          chk('ms-pw-save', 'Enable Power Saving Mode', !!pw.is_power_saving, 'Reduce power draw by sleeping WiFi/Bluetooth and CPU between packets', 'power') +
          '</div>';
      } else if (activeTab === 'bluetooth') {
        var bt = mt.bluetooth || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Bluetooth LE</h4>' + grid +
          fld('Pairing Mode', sel('ms-bt-mode', MT_BT_MODES, bt.mode || 0, 'Random PIN shown on screen, Fixed 6-digit PIN, or No PIN', 'bluetooth'), 'Bluetooth pairing mode') +
          fld('Fixed PIN (6 digits)', inp('ms-bt-pin', 'number', bt.fixed_pin || 123456, '6-digit pairing PIN used when Pairing Mode is Fixed PIN', 'bluetooth', 'min="100000" max="999999"'), 'Fixed Bluetooth PIN') +
          '</div><div style="margin-top:0.65rem;">' +
          chk('ms-bt-en', 'Bluetooth Enabled', bt.enabled !== false, 'Enable or disable Bluetooth LE radio (disabling may disconnect BLE sessions)', 'bluetooth') +
          '</div>';
      } else if (activeTab === 'display') {
        var dp = mt.display || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Display &amp; Screen</h4>' + grid +
          fld('Screen On Timeout (sec)', inp('ms-dp-on', 'number', dp.screen_on_secs || 60, 'Seconds before OLED screen turns off (0 = always on)', 'display', 'min="0"'), 'Screen timeout') +
          fld('Auto Carousel (sec)', inp('ms-dp-car', 'number', dp.auto_screen_carousel_secs || 0, 'Automatically cycle through display pages every N seconds (0 = off)', 'display', 'min="0"'), 'Auto carousel') +
          fld('Display Units', sel('ms-dp-unit', MT_UNITS, dp.units || 0, 'Choose Metric or Imperial units on the node screen', 'display'), 'Display units') +
          fld('OLED Type', sel('ms-dp-oled', MT_OLED, dp.oled || 0, 'Override OLED display controller if Auto detection is wrong', 'display'), 'OLED type') +
          fld('Display Mode', sel('ms-dp-mode', MT_DISP_MODE, dp.displaymode || 0, 'Screen layout color/inversion mode', 'display'), 'Display mode') +
          '</div><div style="display:flex;flex-wrap:wrap;gap:1rem;margin-top:0.65rem;">' +
          chk('ms-dp-flip', 'Flip Screen 180°', !!dp.flip_screen, 'Rotate the built-in display upside down', 'display') +
          chk('ms-dp-wake', 'Wake on Tap / Motion', !!dp.wake_on_tap_or_motion, 'Turn screen on when movement is detected', 'display') +
          '</div>';
      } else if (activeTab === 'network') {
        var nw = mt.network || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Network &amp; WiFi</h4>' + grid +
          fld('WiFi SSID', inp('ms-nw-ssid', 'text', nw.wifi_ssid || '', '2.4 GHz WiFi network name (ESP32 boards only)', 'network'), 'WiFi SSID') +
          fld('WiFi Password (PSK)', inp('ms-nw-psk', 'password', nw.wifi_psk || '', 'WiFi network password', 'network'), 'WiFi password') +
          fld('NTP Server', inp('ms-nw-ntp', 'text', nw.ntp_server || '', 'Time server hostname (e.g. meshtastic.pool.ntp.org)', 'network'), 'NTP server') +
          '</div><div style="display:flex;flex-wrap:wrap;gap:1rem;margin-top:0.65rem;">' +
          chk('ms-nw-wifi', 'WiFi Enabled (disables Bluetooth on ESP32)', !!nw.wifi_enabled, 'Enable WiFi client connection (automatically disables BLE on ESP32)', 'network') +
          chk('ms-nw-eth', 'Ethernet Enabled', !!nw.eth_enabled, 'Enable wired Ethernet module if installed', 'network') +
          '</div>';
      } else if (activeTab === 'telemetry') {
        var tc = mt.telemetry || {};
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Telemetry Module</h4>' + grid +
          fld('Device Metrics Interval (sec)', inp('ms-tc-dev', 'number', tc.device_update_interval || 1800, 'Seconds between battery/voltage/airtime broadcasts', 'telemetry', 'min="0"'), 'Device telemetry interval') +
          fld('Environment Interval (sec)', inp('ms-tc-env', 'number', tc.environment_update_interval || 1800, 'Seconds between temperature/humidity/pressure broadcasts', 'telemetry', 'min="0"'), 'Environment telemetry interval') +
          fld('Air Quality Interval (sec)', inp('ms-tc-aq', 'number', tc.air_quality_interval || 1800, 'Seconds between PM2.5/air quality sensor broadcasts', 'telemetry', 'min="0"'), 'Air quality interval') +
          '</div><div style="display:flex;flex-wrap:wrap;gap:1rem;margin-top:0.65rem;">' +
          chk('ms-tc-enve', 'Environment Sensors Enabled', !!tc.environment_measurement_enabled, 'Enable I2C environment sensors (BME280, BMP280, SHT31, etc.)', 'telemetry') +
          chk('ms-tc-envs', 'Show Environment on Screen', !!tc.environment_screen_enabled, 'Display temperature/humidity on the node OLED screen', 'telemetry') +
          chk('ms-tc-f', 'Display Fahrenheit (°F)', !!tc.environment_display_fahrenheit, 'Show temperature in Fahrenheit instead of Celsius on screen', 'telemetry') +
          chk('ms-tc-aqe', 'Air Quality Sensor Enabled', !!tc.air_quality_enabled, 'Enable connected air quality sensor broadcasts', 'telemetry') +
          '</div>';
      } else if (activeTab === 'maintenance') {
        body.innerHTML = '<h4 style="margin:0 0 0.5rem;">Device Maintenance &amp; Reset Actions</h4>' +
          '<p class="secondary-text" style="font-size:12.5px;margin:0 0 0.85rem;">These commands execute directly on the connected Meshtastic node. All destructive actions ask for confirmation first.</p>' +
          '<div style="display:flex;gap:0.55rem;flex-wrap:wrap;">' +
            '<button type="button" class="btn" title="Restart the connected node in 2 seconds" onclick="msAction(\'reboot\')">Reboot Node</button>' +
            '<button type="button" class="btn" title="Power down the connected node in 2 seconds" onclick="msAction(\'shutdown\')">Shutdown Node</button>' +
            '<button type="button" class="btn" title="Clear the node\'s internal NodeDB of previously heard nodes" onclick="msAction(\'nodedb_reset\')">Reset NodeDB</button>' +
            '<button type="button" class="btn btn-danger" title="Reset configuration settings to defaults while preserving Bluetooth keys" onclick="msAction(\'factory_reset_config\')">Factory Reset Config</button>' +
            '<button type="button" class="btn btn-danger" title="Completely wipe all configuration, channels, NodeDB, and security keys" onclick="msAction(\'factory_reset_device\')">Full Factory Reset</button>' +
          '</div>';
      }
    } else if (proto === 'meshcore') {
      var mc = c.meshcore || {};
      if (activeTab === 'identity') {
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">MeshCore Identity &amp; Advert Location</h4>' + grid +
          fld('Advertisement Name', inp('ms-mc-name', 'text', mc.name || '', 'Node name broadcast in MeshCore advertisements (max 32 chars)', 'identity', 'maxlength="32"'), 'MeshCore node name') +
          fld('Public Key (Read-Only)', inp('ms-mc-pk', 'text', mc.public_key || '(sync to load)', 'Node Ed25519 public identity key', 'identity', 'readonly'), 'Public key') +
          fld('Advert Latitude', inp('ms-mc-lat', 'number', mc.lat || 0, 'Static latitude included in MeshCore advertisements', 'identity', 'step="any"'), 'Advert latitude') +
          fld('Advert Longitude', inp('ms-mc-lng', 'number', mc.lng || 0, 'Static longitude included in MeshCore advertisements', 'identity', 'step="any"'), 'Advert longitude') +
          '</div>';
      } else if (activeTab === 'radio') {
        body.innerHTML = '<h4 style="margin:0 0 0.5rem;">MeshCore Radio Parameters</h4>' +
          '<div style="display:flex;gap:0.4rem;flex-wrap:wrap;margin-bottom:0.75rem;">' +
            '<button type="button" class="btn" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Apply MeshCore US/Canada Narrow preset (910.525 MHz, 62.5 kHz, SF11, CR5)" onclick="msMcPreset(910525,62500,11,5,22)">US/CA Narrow</button>' +
            '<button type="button" class="btn" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Apply MeshCore EU/UK Narrow preset (869.525 MHz, 62.5 kHz, SF11, CR5)" onclick="msMcPreset(869525,62500,11,5,14)">EU/UK Narrow</button>' +
            '<button type="button" class="btn" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Apply MeshCore Long preset (915 MHz, 250 kHz, SF11, CR5)" onclick="msMcPreset(915000,250000,11,5,22)">Long 915</button>' +
            '<button type="button" class="btn" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Apply MeshCore Fast preset (915 MHz, 250 kHz, SF10, CR5)" onclick="msMcPreset(915000,250000,10,5,22)">Fast 915</button>' +
          '</div>' + grid +
          fld('Frequency (kHz)', inp('ms-mc-freq', 'number', mc.radio_freq || 910525, 'Carrier frequency in kHz (e.g. 910525 for 910.525 MHz)', 'radio', 'min="137000" max="2500000"'), 'Frequency in kHz') +
          fld('Bandwidth (Hz)', inp('ms-mc-bw', 'number', mc.radio_bw || 62500, 'LoRa channel bandwidth in Hz (e.g. 62500, 125000, 250000)', 'radio', 'min="7800" max="500000"'), 'Bandwidth in Hz') +
          fld('Spreading Factor (5-12)', inp('ms-mc-sf', 'number', mc.radio_sf || 11, 'LoRa Spreading Factor (higher = longer range, slower airtime)', 'radio', 'min="5" max="12"'), 'Spreading Factor') +
          fld('Coding Rate (5-8)', inp('ms-mc-cr', 'number', mc.radio_cr || 5, 'Forward error correction denominator (5 = 4/5, 8 = 4/8)', 'radio', 'min="5" max="8"'), 'Coding Rate') +
          fld('TX Power (dBm, max ' + (mc.max_tx_power || 22) + ')', inp('ms-mc-txp', 'number', mc.tx_power || 22, 'Transmit power in dBm', 'radio', 'min="0" max="30"'), 'TX power') +
          '</div>';
      } else if (activeTab === 'channels') {
        var mch = (mc.channels && mc.channels[activeChanIdx]) || { index: activeChanIdx, name: '', secret: '' };
        var mcBtns = '';
        for (var j = 0; j < 8; j++) {
          var cj = mc.channels && mc.channels[j];
          mcBtns += '<button type="button" class="btn ' + (j === activeChanIdx ? 'btn-primary' : '') + '" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Edit MeshCore channel slot ' + j + '" onclick="msSelectChan(' + j + ')">Ch ' + j + (cj && cj.name ? (': ' + esc(cj.name)) : '') + '</button>';
        }
        body.innerHTML = '<div style="display:flex;justify-content:space-between;align-items:center;gap:0.5rem;margin-bottom:0.5rem;">' +
          '<h4 style="margin:0;">MeshCore Channels (0-7)</h4>' +
          '<button type="button" class="btn" style="min-height:28px;padding:0.15rem 0.55rem;font-size:12px;" title="Query all 8 channel slots from the MeshCore radio" onclick="msLoadMcChannels()">Fetch Channels</button></div>' +
          '<div style="display:flex;gap:0.35rem;flex-wrap:wrap;margin-bottom:0.75rem;">' + mcBtns + '</div>' + grid +
          fld('Channel Name', inp('ms-mcc-name', 'text', mch.name || '', 'Group channel name (up to 31 characters)', 'channels', 'maxlength="31"'), 'MeshCore channel name') +
          fld('16-Byte Secret (32 Hex Chars)', '<div style="display:flex;gap:0.4rem;">' +
            '<input id="ms-mcc-sec" type="text" class="form-control tabular" style="flex:1;min-height:34px;padding:0.2rem 0.5rem;font-size:12.5px;" value="' + esc(mch.secret || '') + '" title="32 hex characters (16-byte AES-128 channel key)" oninput="msDirty(\'channels\')">' +
            '<button type="button" class="btn" style="min-height:34px;padding:0.2rem 0.6rem;font-size:12px;" title="Generate a random 16-byte hex key" onclick="msGenMcSecret()">Random</button>' +
          '</div>', 'MeshCore channel secret') +
          '</div>';
      } else if (activeTab === 'maintenance') {
        body.innerHTML = '<h4 style="margin:0 0 0.5rem;">MeshCore Device Actions</h4>' +
          '<div style="display:flex;gap:0.55rem;flex-wrap:wrap;">' +
            '<button type="button" class="btn btn-primary" title="Broadcast a MeshCore self-advertisement packet so nearby nodes discover you" onclick="msAction(\'advert\')">Broadcast Self-Advert</button>' +
            '<button type="button" class="btn btn-danger" title="Reboot the connected MeshCore companion radio" onclick="msAction(\'reboot\')">Reboot Radio</button>' +
          '</div>';
      }
    } else {
      var g = c.generic || {};
      if (activeTab === 'at_config') {
        body.innerHTML = '<h4 style="margin:0 0 0.65rem;">Generic LoRa / AT Serial Config Builder</h4>' + grid +
          fld('Command Dialect', sel('ms-g-style', [
            ['at', 'Standard AT+ (AT+FREQ / AT+SF / AT+TXP)', 'Generate standard AT+FREQ / AT+SF / AT+BW / AT+TXP / AT+ADDR lines'],
            ['rylr', 'REYAX RYLR (AT+BAND / AT+PARAMETER / AT+CRFOP)', 'Generate REYAX RYLR896/998 AT+BAND / AT+PARAMETER / AT+CRFOP / AT+ADDRESS lines'],
            ['raw', 'Raw Custom Command', 'Write your own custom serial commands in the box below without auto-overwriting']
          ], g.style || 'at', 'Select your transceiver\'s AT command syntax', 'at_config', 'msUpdateAtPreview()'), 'AT command dialect') +
          fld('Frequency (MHz)', inp('ms-g-freq', 'number', g.freq || 915.0, 'Operating carrier frequency in MHz', 'at_config', 'step="0.001" oninput="msUpdateAtPreview()"'), 'Frequency MHz') +
          fld('Spreading Factor (7-12)', inp('ms-g-sf', 'number', g.sf || 10, 'LoRa Spreading Factor (7-12)', 'at_config', 'min="7" max="12" oninput="msUpdateAtPreview()"'), 'Spreading Factor') +
          fld('Bandwidth (kHz)', inp('ms-g-bw', 'number', g.bw || 125, 'Channel bandwidth in kHz (e.g. 125, 250, 500)', 'at_config', 'oninput="msUpdateAtPreview()"'), 'Bandwidth kHz') +
          fld('TX Power (dBm)', inp('ms-g-txp', 'number', g.tx_power || 20, 'Transmit output power in dBm', 'at_config', 'min="0" max="30" oninput="msUpdateAtPreview()"'), 'TX Power dBm') +
          fld('Node Address / ID', inp('ms-g-addr', 'number', g.addr || 1, 'Local node address (used by RYLR/AT modules)', 'at_config', 'min="0" max="65535" oninput="msUpdateAtPreview()"'), 'Node address') +
          '</div><div style="margin-top:0.75rem;">' +
          fld('Commands to Send (one per line)', '<textarea id="ms-g-cmd" rows="4" class="form-control tabular" style="font-size:12.5px;padding:0.45rem;" title="Review or edit the exact serial lines before transmitting"></textarea>', 'Serial commands') +
          '</div><div style="margin-top:0.6rem;display:flex;gap:0.5rem;">' +
          '<button type="button" class="btn btn-primary" title="Transmit each command line above over USB Serial / BLE UART" onclick="msSendGenericCmds()">Send Commands</button>' +
          '</div>';
        setTimeout(window.msUpdateAtPreview, 0);
      } else {
        body.innerHTML = '<h4 style="margin:0 0 0.5rem;">Generic LoRa Maintenance</h4>' +
          '<div style="display:flex;gap:0.55rem;flex-wrap:wrap;">' +
            '<button type="button" class="btn" title="Send AT+RESET to reboot the serial LoRa module" onclick="msSendGenericOne(\'AT+RESET\', \'Reboot module with AT+RESET?\')">Send AT+RESET</button>' +
            '<button type="button" class="btn btn-danger" title="Send AT+FACTORY to restore factory defaults on the serial LoRa module" onclick="msSendGenericOne(\'AT+FACTORY\', \'Factory reset module with AT+FACTORY?\')">Send AT+FACTORY</button>' +
          '</div>';
      }
    }
  }

  function readActiveSectionData(sec) {
    var proto = getProto();
    if (proto === 'meshtastic') {
      var mt = getEng().state.config.meshtastic;
      if (sec === 'owner') return { id: (mt.owner && mt.owner.id) || '', long_name: valOf('ms-o-long'), short_name: valOf('ms-o-short'), is_licensed: chkOf('ms-o-lic') };
      if (sec === 'device') return { role: intOf('ms-d-role'), rebroadcast_mode: intOf('ms-d-reb'), node_info_broadcast_secs: intOf('ms-d-ni'), tzdef: valOf('ms-d-tz'), led_heartbeat_disabled: chkOf('ms-d-led'), double_tap_as_button_press: chkOf('ms-d-dtap'), disable_triple_click: chkOf('ms-d-tri') };
      if (sec === 'lora') return { region: intOf('ms-l-reg'), modem_preset: intOf('ms-l-pre'), hop_limit: intOf('ms-l-hop'), tx_power: intOf('ms-l-txp'), channel_num: intOf('ms-l-ch'), override_frequency: numOf('ms-l-ofreq'), bandwidth: intOf('ms-l-bw'), spread_factor: intOf('ms-l-sf'), coding_rate: intOf('ms-l-cr'), use_preset: chkOf('ms-l-usep'), tx_enabled: chkOf('ms-l-txen'), ignore_mqtt: chkOf('ms-l-igmq'), config_ok_to_mqtt: chkOf('ms-l-okmq') };
      if (sec === 'channels') return { index: activeChanIdx, role: intOf('ms-c-role'), name: valOf('ms-c-name'), psk: valOf('ms-c-psk'), uplink_enabled: chkOf('ms-c-up'), downlink_enabled: chkOf('ms-c-dn') };
      if (sec === 'position') return { gps_mode: intOf('ms-p-mode'), position_broadcast_secs: intOf('ms-p-bcast'), gps_update_interval: intOf('ms-p-upd'), broadcast_smart_minimum_distance: intOf('ms-p-sdist'), broadcast_smart_minimum_interval_secs: intOf('ms-p-sint'), position_broadcast_smart_enabled: chkOf('ms-p-smart'), fixed_position: chkOf('ms-p-fixed') };
      if (sec === 'power') return { on_battery_shutdown_after_secs: intOf('ms-pw-shut'), wait_bluetooth_secs: intOf('ms-pw-bt'), sds_secs: intOf('ms-pw-sds'), ls_secs: intOf('ms-pw-ls'), min_wake_secs: intOf('ms-pw-wake'), is_power_saving: chkOf('ms-pw-save') };
      if (sec === 'bluetooth') return { mode: intOf('ms-bt-mode'), fixed_pin: intOf('ms-bt-pin'), enabled: chkOf('ms-bt-en') };
      if (sec === 'display') return { screen_on_secs: intOf('ms-dp-on'), auto_screen_carousel_secs: intOf('ms-dp-car'), units: intOf('ms-dp-unit'), oled: intOf('ms-dp-oled'), displaymode: intOf('ms-dp-mode'), flip_screen: chkOf('ms-dp-flip'), wake_on_tap_or_motion: chkOf('ms-dp-wake') };
      if (sec === 'network') return { wifi_ssid: valOf('ms-nw-ssid'), wifi_psk: valOf('ms-nw-psk'), ntp_server: valOf('ms-nw-ntp'), wifi_enabled: chkOf('ms-nw-wifi'), eth_enabled: chkOf('ms-nw-eth') };
      if (sec === 'telemetry') return { device_update_interval: intOf('ms-tc-dev'), environment_update_interval: intOf('ms-tc-env'), air_quality_interval: intOf('ms-tc-aq'), environment_measurement_enabled: chkOf('ms-tc-enve'), environment_screen_enabled: chkOf('ms-tc-envs'), environment_display_fahrenheit: chkOf('ms-tc-f'), air_quality_enabled: chkOf('ms-tc-aqe') };
    } else if (proto === 'meshcore') {
      if (sec === 'identity') return { name: valOf('ms-mc-name'), lat: numOf('ms-mc-lat'), lng: numOf('ms-mc-lng') };
      if (sec === 'radio') return { radio_freq: intOf('ms-mc-freq'), radio_bw: intOf('ms-mc-bw'), radio_sf: intOf('ms-mc-sf'), radio_cr: intOf('ms-mc-cr'), tx_power: intOf('ms-mc-txp') };
      if (sec === 'channels') return { index: activeChanIdx, name: valOf('ms-mcc-name'), secret: valOf('ms-mcc-sec') };
    }
    return {};
  }

  function stashCurrentTabToCache() {
    var eng = getEng();
    if (!eng || !dirty[activeTab]) return;
    var proto = getProto();
    var data = readActiveSectionData(activeTab);
    if (proto === 'meshtastic') {
      if (activeTab === 'channels') eng.state.config.meshtastic.channels[activeChanIdx] = data;
      else eng.state.config.meshtastic[activeTab] = Object.assign({}, eng.state.config.meshtastic[activeTab] || {}, data);
    } else if (proto === 'meshcore') {
      if (activeTab === 'channels') eng.state.config.meshcore.channels[activeChanIdx] = data;
      else Object.assign(eng.state.config.meshcore, data);
    }
  }

  window.msDirty = markDirty;
  window.msSelectTab = function (tabId) {
    stashCurrentTabToCache();
    activeTab = tabId;
    renderTabs();
    renderBody();
  };
  window.msSelectChan = function (idx) {
    stashCurrentTabToCache();
    activeChanIdx = idx;
    renderBody();
  };
  window.msGenPSK = function (bytes) {
    var arr = new Uint8Array(bytes);
    crypto.getRandomValues(arr);
    var bin = '';
    for (var i = 0; i < arr.length; i++) bin += String.fromCharCode(arr[i]);
    window.msSetPSK(btoa(bin));
  };
  window.msSetPSK = function (v) {
    var el = document.getElementById('ms-c-psk');
    if (el) { el.value = v; markDirty('channels'); }
  };
  window.msGenMcSecret = function () {
    var arr = new Uint8Array(16);
    crypto.getRandomValues(arr);
    var hex = Array.from(arr).map(function (b) { return ('0' + b.toString(16)).slice(-2); }).join('').toUpperCase();
    var el = document.getElementById('ms-mcc-sec');
    if (el) { el.value = hex; markDirty('channels'); }
  };
  window.msMcPreset = function (freq, bw, sf, cr, txp) {
    document.getElementById('ms-mc-freq').value = String(freq);
    document.getElementById('ms-mc-bw').value = String(bw);
    document.getElementById('ms-mc-sf').value = String(sf);
    document.getElementById('ms-mc-cr').value = String(cr);
    document.getElementById('ms-mc-txp').value = String(txp);
    markDirty('radio');
  };
  window.msLoadMcChannels = async function () {
    try {
      setStatus('Fetching MeshCore channels 0-7...');
      await getEng().requestMeshCoreChannels();
      setStatus('Requested MeshCore channels 0-7.');
    } catch (e) { setStatus(e.message, true); }
  };
  window.msUpdateAtPreview = function () {
    var style = valOf('ms-g-style'), freq = numOf('ms-g-freq') || 915, sf = intOf('ms-g-sf') || 10, bw = numOf('ms-g-bw') || 125, txp = intOf('ms-g-txp') || 20, addr = intOf('ms-g-addr') || 1;
    var el = document.getElementById('ms-g-cmd');
    if (!el || style === 'raw') return;
    if (style === 'rylr') {
      var bwCode = bw <= 125 ? 7 : (bw <= 250 ? 8 : 9);
      el.value = ['AT+BAND=' + Math.round(freq * 1e6), 'AT+PARAMETER=' + sf + ',' + bwCode + ',1,12', 'AT+CRFOP=' + txp, 'AT+ADDRESS=' + addr].join('\n');
    } else {
      el.value = ['AT+FREQ=' + freq.toFixed(3), 'AT+SF=' + sf, 'AT+BW=' + bw, 'AT+TXP=' + txp, 'AT+ADDR=' + addr].join('\n');
    }
  };
  window.msSendGenericCmds = async function () {
    var lines = valOf('ms-g-cmd').split(/\r?\n/).map(function (s) { return s.trim(); }).filter(Boolean);
    if (!lines.length) { setStatus('No commands to send.', true); return; }
    try {
      for (var i = 0; i < lines.length; i++) await getEng().sendGenericAT(lines[i]);
      setStatus('Sent ' + lines.length + ' command(s) to serial LoRa radio.');
    } catch (e) { setStatus('Send failed: ' + e.message, true); }
  };
  window.msSendGenericOne = async function (cmd, promptTxt) {
    if (!confirm(promptTxt)) return;
    try { await getEng().sendGenericAT(cmd); setStatus('Sent ' + cmd); }
    catch (e) { setStatus(e.message, true); }
  };

  window.msApplySection = async function () {
    var eng = getEng();
    if (!eng || !eng.state.connected) { setStatus('Radio is not connected.', true); return; }
    var proto = getProto();
    var data = readActiveSectionData(activeTab);
    try {
      setStatus('Applying ' + activeTab + ' settings...');
      if (proto === 'meshtastic') {
        await eng.saveMeshtasticSection(activeTab === 'channels' ? 'channel' : activeTab, data);
      } else if (proto === 'meshcore') {
        await eng.saveMeshCoreSection(activeTab === 'channels' ? 'channel' : activeTab, data);
      }
      delete dirty[activeTab];
      updateDirtyUI();
      setStatus('Saved ' + activeTab + ' settings to node.');
    } catch (e) { setStatus('Save failed: ' + e.message, true); }
  };

  window.msSaveAllModified = async function () {
    var eng = getEng();
    if (!eng || !eng.state.connected || getProto() !== 'meshtastic') return;
    stashCurrentTabToCache();
    var keys = Object.keys(dirty);
    if (!keys.length) return;
    var batch = {};
    var mt = eng.state.config.meshtastic;
    keys.forEach(function (k) {
      if (k === 'channels') {
        batch.channels = Object.keys(mt.channels).map(function (idx) { return mt.channels[idx]; });
      } else {
        batch[k] = mt[k] || {};
      }
    });
    try {
      setStatus('Committing ' + keys.length + ' modified section(s) in one transaction...');
      await eng.saveMeshtasticBatch(batch);
      dirty = {};
      updateDirtyUI();
      setStatus('All modified settings committed. The node may reboot briefly if radio/network settings changed.');
    } catch (e) { setStatus('Batch save failed: ' + e.message, true); }
  };

  window.msAction = async function (action) {
    var eng = getEng();
    if (!eng || !eng.state.connected) { setStatus('Radio is not connected.', true); return; }
    var labels = {
      reboot: 'Reboot the connected node now?',
      shutdown: 'Shut down the connected node? You will need physical access to turn it back on.',
      nodedb_reset: 'Reset the node\'s internal NodeDB?',
      factory_reset_config: 'Factory reset all configuration settings on this node?',
      factory_reset_device: 'FULL FACTORY RESET: Wipe all settings, channels, NodeDB, and security keys?',
      advert: 'Broadcast a MeshCore self-advertisement packet now?'
    };
    if (action !== 'advert' && !confirm(labels[action] || ('Run ' + action + '?'))) return;
    try {
      if (getProto() === 'meshtastic') await eng.sendMeshtasticAction(action);
      else if (getProto() === 'meshcore') await eng.sendMeshCoreAction(action);
      setStatus('Sent action: ' + action + '.');
    } catch (e) { setStatus('Action failed: ' + e.message, true); }
  };

  window.msReloadFromNode = async function () {
    var eng = getEng();
    if (!eng || !eng.state.connected) return;
    setStatus('Requesting fresh configuration from connected node...');
    try {
      await eng.requestConfig();
      if (getProto() === 'meshcore') await eng.requestMeshCoreChannels();
      dirty = {};
      updateDirtyUI();
      renderBody();
      setStatus('Sync requested from node.');
    } catch (e) { setStatus('Sync failed: ' + e.message, true); }
  };

  window.meshOpenSettingsModal = function () {
    var eng = getEng();
    var dlg = document.getElementById('mesh-settings-modal');
    if (!dlg || !eng || !eng.state.connected) return;
    var proto = getProto();
    var fwBadge = document.getElementById('ms-fw-badge');
    if (fwBadge) {
      var fw = proto === 'meshtastic'
        ? ('Meshtastic' + (eng.state.config.meshtastic.metadata.firmware_version ? (' ' + eng.state.config.meshtastic.metadata.firmware_version) : ''))
        : (proto === 'meshcore' ? 'MeshCore Companion' : 'Generic LoRa / AT');
      fwBadge.textContent = fw;
    }
    var tabs = TABS_BY_PROTO[proto] || TABS_BY_PROTO.meshtastic;
    activeTab = tabs[0].id;
    dirty = {};
    setStatus('');
    updateDirtyUI();
    renderBody();
    dlg.showModal();
  };

  document.addEventListener('DOMContentLoaded', function () {
    var eng = getEng();
    if (eng) {
      eng.on(function (ev) {
        var dlg = document.getElementById('mesh-settings-modal');
        if (!dlg || !dlg.open) return;
        if (ev === 'config' && !dirty[activeTab]) {
          var fwBadge = document.getElementById('ms-fw-badge');
          if (fwBadge && getProto() === 'meshtastic' && eng.state.config.meshtastic.metadata.firmware_version) {
            fwBadge.textContent = 'Meshtastic ' + eng.state.config.meshtastic.metadata.firmware_version;
          }
          renderBody();
        }
        if (ev === 'status' && !eng.state.connected) dlg.close();
      });
    }
  });
})();
