/* Ark LoRa mesh radio engine.
 * Loaded on every page for the host/admin so the radio auto-reconnects after navigation, new messages raise
 * notifications and a sidebar unread badge, and queued sends from admin clients are transmitted by the host radio.
 * Protocols: Meshtastic (protobuf over Web Serial / BLE), MeshCore companion, and generic line-oriented serial/AT.
 */
(function () {
  'use strict';
  if (window.ArkMesh || !window.ARK_IS_LOCAL) return;

  var IS_HOST = !!window.ARK_IS_HOST;
  var PREF_KEY = 'ark_mesh_last';
  var MESHTASTIC_SVC = '6ba1b218-15a8-461f-9fa8-5dcae273eafd';
  var MESHTASTIC_TORADIO = 'f75c76d2-129e-4dad-a1dd-7866124401e7';
  var MESHTASTIC_FROMRADIO = '2c55e69e-4993-11ed-b878-0242ac120002';
  var MESHTASTIC_FROMNUM = 'ed9da18c-a800-4f66-a670-aa7547e34453';
  var NUS_SVC = '6e400001-b5a3-f393-e0a9-e50e24dcca9e';
  var NUS_RX = '6e400002-b5a3-f393-e0a9-e50e24dcca9e';
  var NUS_TX = '6e400003-b5a3-f393-e0a9-e50e24dcca9e';
  var BYTE_LIMITS = { meshtastic: 228, meshcore: 160, generic: 200 };

  var S = {
    transport: null, proto: 'meshtastic', baud: 115200, connected: false, owner: null, busy: false,
    myNodeNum: 0, bleName: '', statusText: '', rawLines: [], nodeNames: {}, nodeTouch: {}
  };
  var serialPort = null, serialReader = null, serialWriter = null, serialKeepReading = false;
  var bleDevice = null, bleServer = null, bleWriteChar = null, bleFromRadioChar = null, bleFromNumChar = null, bleMode = null;
  var rxBuf = new Uint8Array(0);
  var pendingTraces = {};
  var manualDisconnect = false;
  var listeners = [];
  var textDec = new TextDecoder('utf-8', { fatal: false });
  var textEnc = new TextEncoder();
  var bc = null;
  try { if ('BroadcastChannel' in window) bc = new BroadcastChannel('ark-mesh'); } catch (_) {}

  function on(fn) { listeners.push(fn); }
  function emit(type, detail) {
    listeners.slice().forEach(function (fn) { try { fn(type, detail || {}); } catch (_) {} });
  }

  // ---- preferences -------------------------------------------------------------------------------------------
  function loadPrefs() {
    try { return JSON.parse(localStorage.getItem(PREF_KEY) || '{}') || {}; } catch (_) { return {}; }
  }
  function savePrefs(patch) {
    var p = loadPrefs();
    Object.keys(patch).forEach(function (k) { p[k] = patch[k]; });
    try { localStorage.setItem(PREF_KEY, JSON.stringify(p)); } catch (_) {}
  }
  (function initPrefs() {
    var p = loadPrefs();
    if (p.proto) S.proto = p.proto;
    if (p.baud) S.baud = p.baud;
  })();

  // ---- utilities ---------------------------------------------------------------------------------------------
  function hexStr(u8) {
    var out = [];
    for (var i = 0; i < u8.length && i < 64; i++) out.push(('0' + u8[i].toString(16)).slice(-2));
    if (u8.length > 64) out.push('...');
    return out.join(' ');
  }
  function logRaw(dir, text) {
    var line = '[' + new Date().toLocaleTimeString() + '] ' + dir + ' ' + text;
    S.rawLines.push(line);
    if (S.rawLines.length > 150) S.rawLines = S.rawLines.slice(-150);
    emit('log', { line: line });
  }
  function postForm(url, obj) {
    var fd = new URLSearchParams();
    Object.keys(obj).forEach(function (k) { fd.set(k, String(obj[k] == null ? '' : obj[k])); });
    return fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/x-www-form-urlencoded' }, body: fd.toString() })
      .then(function (r) { return r.json(); }).catch(function () { return null; });
  }
  function onMeshPage() {
    return !!(document.body && document.body.hasAttribute('data-mesh-page') && !document.hidden);
  }
  function setConn(connected, text) {
    S.connected = connected;
    S.statusText = text || '';
    if (!connected) { S.myNodeNum = connected ? S.myNodeNum : S.myNodeNum; }
    updateNavDot();
    emit('status', { connected: connected, text: text || '' });
  }

  // ---- sidebar badge / dot -----------------------------------------------------------------------------------
  var lastUnreadFetch = 0, hostRadioSeen = false;
  function updateNavDot() {
    var dot = document.getElementById('nav-mesh-dot');
    if (!dot) return;
    var up = S.connected || hostRadioSeen;
    dot.style.display = up ? 'inline-block' : 'none';
    dot.title = S.connected ? 'Radio connected in this browser' : 'Host radio connected';
  }
  function refreshUnread(force) {
    var now = Date.now();
    if (!force && now - lastUnreadFetch < 1500) return;
    lastUnreadFetch = now;
    fetch('/api/mesh/unread').then(function (r) { return r.ok ? r.json() : null; }).then(function (d) {
      if (!d || !d.ok) return;
      hostRadioSeen = !!d.host_radio;
      var badge = document.getElementById('nav-mesh-badge');
      if (badge) {
        badge.textContent = d.unread > 99 ? '99+' : String(d.unread);
        badge.style.display = d.unread > 0 ? 'inline-block' : 'none';
      }
      updateNavDot();
      emit('unread', { unread: d.unread });
    }).catch(function () {});
  }
  function toastRx(text) {
    if (!onMeshPage() && window.arkShowDownloadToast) window.arkShowDownloadToast(text);
  }
  var lockRelease = null;
  var releaseWaiters = [];
  if (bc) {
    bc.onmessage = function (ev) {
      var d = ev && ev.data;
      if (!d) return;
      if (d.type === 'rx') { toastRx(d.text); refreshUnread(true); emit('data', {}); }
      if (d.type === 'data') emit('data', {});
      if (d.type === 'release_radio' && S.owner === true) {
        (async function () {
          try { if (S.connected || serialPort || bleDevice) await disconnect(true); } catch (_) {}
          S.owner = false;
          if (lockRelease) { var rel = lockRelease; lockRelease = null; rel(); }
          bc.postMessage({ type: 'radio_released' });
        })();
      }
      if (d.type === 'radio_released') {
        releaseWaiters.splice(0).forEach(function (fn) { try { fn(); } catch (_) {} });
      }
    };
  }

  // ---- persistence ------------------------------------------------------------------------------------------
  function persistMessage(m) {
    return postForm('/api/mesh/message', m).then(function (res) {
      if (res && res.ok && !res.duplicate && m.direction === 'rx') {
        var who = m.from_name || m.from_id || 'Node';
        var body = String(m.body || '');
        var text = 'Mesh \u00b7 ' + who + ': ' + (body.length > 90 ? body.slice(0, 90) + '\u2026' : body);
        toastRx(text);
        if (bc) bc.postMessage({ type: 'rx', text: text });
        refreshUnread(true);
      }
      emit('data', {});
      if (bc) bc.postMessage({ type: 'data' });
      return res;
    });
  }
  function persistNode(n) {
    return postForm('/api/mesh/node', n).then(function (res) { emit('data', {}); return res; });
  }
  function touchNode(id, fields) {
    // Live packets refresh last-heard/SNR/hops for the sender, throttled to once per 20s per node.
    var now = Date.now();
    if (!id || (S.nodeTouch[id] && now - S.nodeTouch[id] < 20000 && !fields.force)) return;
    S.nodeTouch[id] = now;
    var payload = { node_id: id, protocol: S.proto };
    Object.keys(fields).forEach(function (k) { if (k !== 'force') payload[k] = fields[k]; });
    persistNode(payload);
  }
  function markAck(packetId, status) {
    postForm('/api/mesh/message/status', { packet_id: packetId, status: status }).then(function () {
      emit('ack', { packet_id: packetId, status: status });
      emit('data', {});
      if (bc) bc.postMessage({ type: 'data' });
    });
  }
  function persistTraceroute(tr) {
    return postForm('/api/mesh/traceroute', {
      protocol: tr.protocol || S.proto,
      from_id: tr.from_id || '',
      to_id: tr.to_id || '',
      route_towards: JSON.stringify(tr.route_towards || []),
      snr_towards: JSON.stringify(tr.snr_towards || []),
      route_back: JSON.stringify(tr.route_back || []),
      snr_back: JSON.stringify(tr.snr_back || []),
      rtt_ms: tr.rtt_ms || 0
    }).then(function (res) {
      emit('traceroute', { traceroute: (res && res.traceroute) || tr });
      emit('data', {});
      if (bc) bc.postMessage({ type: 'data' });
      return res;
    });
  }

  // ---- minimal protobuf codec (Meshtastic) ------------------------------------------------------------------
  function pbVarint(v) {
    var out = [];
    v = v >>> 0;
    while (v > 0x7f) { out.push((v & 0x7f) | 0x80); v >>>= 7; }
    out.push(v);
    return out;
  }
  function pbTag(field, wire) { return pbVarint((field << 3) | wire); }
  function pbBytes(field, u8) {
    var a = pbTag(field, 2).concat(pbVarint(u8.length));
    var out = new Uint8Array(a.length + u8.length);
    out.set(a, 0);
    out.set(u8, a.length);
    return out;
  }
  function pbFixed32(field, val) {
    var tag = pbTag(field, 5);
    var out = new Uint8Array(tag.length + 4);
    out.set(tag, 0);
    new DataView(out.buffer).setUint32(tag.length, val >>> 0, true);
    return out;
  }
  function pbUint(field, val) { return new Uint8Array(pbTag(field, 0).concat(pbVarint(val))); }
  function concatU8(list) {
    var len = 0;
    list.forEach(function (a) { len += a.length; });
    var out = new Uint8Array(len), off = 0;
    list.forEach(function (a) { out.set(a, off); off += a.length; });
    return out;
  }
  function pbDecode(buf) {
    var fields = {}, i = 0;
    while (i < buf.length) {
      var tag = 0, shift = 0;
      while (i < buf.length) {
        var b = buf[i++];
        tag |= (b & 0x7f) << shift;
        if ((b & 0x80) === 0) break;
        shift += 7;
      }
      var fnum = tag >>> 3, wire = tag & 7, val = null;
      if (wire === 0) {
        var lo = 0, shift0 = 0;
        while (i < buf.length) {
          var vb = buf[i++];
          if (shift0 < 32) lo |= ((vb & 0x7f) << shift0);
          if ((vb & 0x80) === 0) break;
          shift0 += 7;
        }
        val = lo >>> 0;
      } else if (wire === 1) {
        if (i + 8 > buf.length) break;
        val = buf.slice(i, i + 8); i += 8;
      } else if (wire === 2) {
        var l = 0, s2 = 0;
        while (i < buf.length) {
          var lb = buf[i++];
          l |= (lb & 0x7f) << s2;
          if ((lb & 0x80) === 0) break;
          s2 += 7;
        }
        if (i + l > buf.length) break;
        val = buf.slice(i, i + l); i += l;
      } else if (wire === 5) {
        if (i + 4 > buf.length) break;
        val = buf.slice(i, i + 4); i += 4;
      } else { break; }
      if (!fields[fnum]) fields[fnum] = [];
      fields[fnum].push(val);
    }
    return fields;
  }
  function u8ToUint32LE(u8) { return (!u8 || u8.length < 4) ? 0 : new DataView(u8.buffer, u8.byteOffset, 4).getUint32(0, true); }
  function u8ToFloat32LE(u8) { return (!u8 || u8.length < 4) ? 0 : new DataView(u8.buffer, u8.byteOffset, 4).getFloat32(0, true); }
  function u8ToInt32LE(u8) { return (!u8 || u8.length < 4) ? 0 : new DataView(u8.buffer, u8.byteOffset, 4).getInt32(0, true); }
  function isBytes(a) { return a && a[0] instanceof Uint8Array; }
  function fmtNodeID(num) { return num ? '!' + (num >>> 0).toString(16).padStart(8, '0') : ''; }
  function r1(x) { return Math.round(x * 10) / 10; }

  function decodePosition(bytes) {
    var pos = pbDecode(bytes), lat = 0, lng = 0;
    if (pos[1] && pos[1][0] instanceof Uint8Array) lat = u8ToInt32LE(pos[1][0]) / 1e7;
    if (pos[2] && pos[2][0] instanceof Uint8Array) lng = u8ToInt32LE(pos[2][0]) / 1e7;
    if (lat < -90 || lat > 90 || lng < -180 || lng > 180) { lat = 0; lng = 0; }
    return { lat: lat, lng: lng };
  }
  function decodeUser(bytes) {
    var u = pbDecode(bytes), out = { long_name: '', short_name: '', hardware: '', role: '' };
    if (isBytes(u[2])) out.long_name = textDec.decode(u[2][0]);
    if (isBytes(u[3])) out.short_name = textDec.decode(u[3][0]);
    if (u[5]) out.hardware = 'HW#' + u[5][0];
    if (u[7]) out.role = String(u[7][0]);
    else if (out.long_name || out.short_name || out.hardware) out.role = '0';
    return out;
  }
  function decodeRepeatedFixed32(arr) {
    var out = [];
    if (!arr) return out;
    arr.forEach(function (item) {
      if (item instanceof Uint8Array) {
        for (var i = 0; i + 4 <= item.length; i += 4) {
          out.push(new DataView(item.buffer, item.byteOffset + i, 4).getUint32(0, true));
        }
      } else if (typeof item === 'number') {
        out.push(item >>> 0);
      }
    });
    return out;
  }
  function decodeRepeatedInt32(arr) {
    var out = [];
    if (!arr) return out;
    arr.forEach(function (item) {
      if (item instanceof Uint8Array) {
        var i = 0;
        while (i < item.length) {
          var lo = 0, shift = 0;
          while (i < item.length) {
            var b = item[i++];
            if (shift < 32) lo |= ((b & 0x7f) << shift);
            if ((b & 0x80) === 0) break;
            shift += 7;
          }
          out.push(lo | 0);
        }
      } else if (typeof item === 'number') {
        out.push(item | 0);
      }
    });
    return out;
  }
  function decodeRouteDiscovery(bytes) {
    var rd = pbDecode(bytes);
    return {
      route_towards: decodeRepeatedFixed32(rd[1]).map(fmtNodeID).filter(Boolean),
      snr_towards: decodeRepeatedInt32(rd[2]).map(function (v) { return v === -128 ? -32 : r1(v / 4.0); }),
      route_back: decodeRepeatedFixed32(rd[3]).map(fmtNodeID).filter(Boolean),
      snr_back: decodeRepeatedInt32(rd[4]).map(function (v) { return v === -128 ? -32 : r1(v / 4.0); })
    };
  }

  function handleMeshtasticProtobuf(payload) {
    var fr = pbDecode(payload);
    if (isBytes(fr[3])) { // my_info
      var mi = pbDecode(fr[3][0]);
      if (mi[1]) {
        S.myNodeNum = mi[1][0] >>> 0;
        logRaw('RX', 'Meshtastic my_info node=' + fmtNodeID(S.myNodeNum));
        emit('mynode', { id: fmtNodeID(S.myNodeNum) });
      }
    }
    if (isBytes(fr[4])) { // node_info
      var ni = pbDecode(fr[4][0]);
      var num = ni[1] ? (ni[1][0] >>> 0) : 0;
      if (num) {
        var nid = fmtNodeID(num);
        var user = isBytes(ni[2]) ? decodeUser(ni[2][0]) : { long_name: '', short_name: '', hardware: '', role: '' };
        var lat = 0, lng = 0, batt = -1, snr = 0, volt = 0;
        if (isBytes(ni[3])) { var p = decodePosition(ni[3][0]); lat = p.lat; lng = p.lng; }
        if (ni[4] && ni[4][0] instanceof Uint8Array) snr = u8ToFloat32LE(ni[4][0]);
        if (isBytes(ni[6])) {
          var dm = pbDecode(ni[6][0]);
          if (dm[1]) batt = Math.min(100, Math.round(dm[1][0]));
          if (dm[2] && dm[2][0] instanceof Uint8Array) volt = r1(u8ToFloat32LE(dm[2][0]) * 10) / 10;
        }
        if (user.long_name || user.short_name) S.nodeNames[nid] = user.long_name || user.short_name;
        S.nodeTouch[nid] = Date.now();
        persistNode({ node_id: nid, short_name: user.short_name, long_name: user.long_name, hardware: user.hardware, role: user.role, protocol: 'meshtastic', lat: lat, lng: lng, battery: batt, snr: snr, rssi: 0, voltage: volt });
        logRaw('RX', 'Meshtastic node_info ' + nid + ' (' + (user.long_name || user.short_name || 'unknown') + ')');
      }
    }
    if (isBytes(fr[6])) { // log_record
      var lr = pbDecode(fr[6][0]);
      if (isBytes(lr[1])) logRaw('LOG', textDec.decode(lr[1][0]).trim());
    }
    if (fr[7]) logRaw('SYS', 'Meshtastic config_complete_id=' + fr[7][0]);

    if (!isBytes(fr[2])) return; // MeshPacket
    var pkt = pbDecode(fr[2][0]);
    var fromNum = pkt[1] ? u8ToUint32LE(pkt[1][0]) : 0;
    var toNum = pkt[2] ? u8ToUint32LE(pkt[2][0]) : 0xffffffff;
    var ch = pkt[3] ? String(pkt[3][0]) : '0';
    var snrVal = pkt[8] ? u8ToFloat32LE(pkt[8][0]) : 0;
    var rssiVal = pkt[12] ? (pkt[12][0] | 0) : 0;
    var pktId = pkt[6] ? String(u8ToUint32LE(pkt[6][0])) : '';
    var hops = -1;
    if (pkt[9] && pkt[15] && pkt[15][0] > 0) hops = Math.max(0, pkt[15][0] - pkt[9][0]);
    var fid = fmtNodeID(fromNum);
    var isSelf = fromNum && fromNum === S.myNodeNum;
    if (fromNum && !isSelf) touchNode(fid, { snr: snrVal, rssi: rssiVal, hops: hops });
    if (!isBytes(pkt[4])) return;

    var dataMsg = pbDecode(pkt[4][0]);
    var portnum = dataMsg[1] ? dataMsg[1][0] : 0;
    var pay = isBytes(dataMsg[2]) ? dataMsg[2][0] : null;

    if (portnum === 1 && pay) { // TEXT_MESSAGE_APP
      var txt = textDec.decode(pay);
      var tid = toNum === 0xffffffff ? '^all' : fmtNodeID(toNum);
      persistMessage({
        protocol: 'meshtastic', direction: 'rx', channel: ch, from_id: fid,
        from_name: S.nodeNames[fid] || fid, to_id: tid, body: txt, snr: snrVal, rssi: rssiVal, packet_id: pktId
      });
      logRaw('RX', 'Meshtastic TEXT from ' + fid + ' ch=' + ch + ': ' + txt);
    } else if (portnum === 3 && pay && !isSelf) { // POSITION_APP
      var pp = decodePosition(pay);
      if (pp.lat || pp.lng) {
        touchNode(fid, { lat: pp.lat, lng: pp.lng, snr: snrVal, rssi: rssiVal, hops: hops, force: true });
        logRaw('RX', 'Meshtastic POSITION ' + fid + ' ' + pp.lat.toFixed(5) + ',' + pp.lng.toFixed(5));
      }
    } else if (portnum === 4 && pay && !isSelf) { // NODEINFO_APP (User)
      var u = decodeUser(pay);
      if (u.long_name || u.short_name) {
        S.nodeNames[fid] = u.long_name || u.short_name;
        touchNode(fid, { long_name: u.long_name, short_name: u.short_name, hardware: u.hardware, role: u.role, snr: snrVal, rssi: rssiVal, hops: hops, force: true });
        logRaw('RX', 'Meshtastic NODEINFO ' + fid + ' (' + (u.long_name || u.short_name) + ')');
      }
    } else if (portnum === 67 && pay && !isSelf) { // TELEMETRY_APP
      var tel = pbDecode(pay), f = { snr: snrVal, rssi: rssiVal, hops: hops, force: true };
      if (isBytes(tel[2])) {
        var dev = pbDecode(tel[2][0]);
        if (dev[1]) f.battery = Math.min(100, Math.round(dev[1][0]));
        if (dev[2] && dev[2][0] instanceof Uint8Array) f.voltage = Math.round(u8ToFloat32LE(dev[2][0]) * 100) / 100;
      }
      if (isBytes(tel[3])) {
        var env = pbDecode(tel[3][0]);
        if (env[1] && env[1][0] instanceof Uint8Array) f.temp = r1(u8ToFloat32LE(env[1][0]));
        if (env[2] && env[2][0] instanceof Uint8Array) f.humidity = r1(u8ToFloat32LE(env[2][0]));
        if (env[3] && env[3][0] instanceof Uint8Array) f.pressure = r1(u8ToFloat32LE(env[3][0]));
      }
      touchNode(fid, f);
      logRaw('RX', 'Meshtastic TELEMETRY ' + fid + ' ' + JSON.stringify({ battery: f.battery, temp: f.temp, humidity: f.humidity }));
    } else if (portnum === 5) { // ROUTING_APP: delivery ACK / NAK for one of our packets
      var reqId = dataMsg[6] && dataMsg[6][0] instanceof Uint8Array ? String(u8ToUint32LE(dataMsg[6][0])) : '';
      if (reqId) {
        var rt = pay ? pbDecode(pay) : {};
        var reason = rt[3] ? rt[3][0] : 0;
        markAck(reqId, reason === 0 ? 'acked' : 'failed');
        logRaw('RX', 'Meshtastic ' + (reason === 0 ? 'ACK' : 'NAK(' + reason + ')') + ' for packet ' + reqId);
      }
    } else if (portnum === 70 && !isSelf) { // TRACEROUTE_APP (RouteDiscovery response)
      var trReqId = dataMsg[6] && dataMsg[6][0] instanceof Uint8Array ? String(u8ToUint32LE(dataMsg[6][0])) : '';
      var rd = pay ? decodeRouteDiscovery(pay) : { route_towards: [], snr_towards: [], route_back: [], snr_back: [] };
      // Append final hop SNR to snr_back if packet SNR is present and snr_back has room.
      if (snrVal && rd.snr_back.length === rd.route_back.length) rd.snr_back.push(r1(snrVal));
      var pend = trReqId ? pendingTraces['mt:' + trReqId] : null;
      if (pend) delete pendingTraces['mt:' + trReqId];
      var rtt = pend ? Math.max(0, Date.now() - pend.sentAt) : 0;
      var originId = S.myNodeNum ? fmtNodeID(S.myNodeNum) : (toNum !== 0xffffffff ? fmtNodeID(toNum) : 'local');
      persistTraceroute({
        protocol: 'meshtastic', from_id: originId, to_id: fid,
        route_towards: rd.route_towards, snr_towards: rd.snr_towards,
        route_back: rd.route_back, snr_back: rd.snr_back, rtt_ms: rtt
      });
      logRaw('RX', 'Meshtastic TRACEROUTE from ' + fid + ' fwd=' + JSON.stringify(rd.route_towards) + ' back=' + JSON.stringify(rd.route_back) + (rtt ? ' (' + rtt + 'ms)' : ''));
    }
  }

  function buildMeshtasticToRadio(portnum, payloadBytes, destNum, chNum, wantAck, wantResponse) {
    var dParts = [pbUint(1, portnum), pbBytes(2, payloadBytes)];
    if (wantResponse) dParts.push(pbUint(3, 1));
    var dataPb = concatU8(dParts);
    var pktId = (Math.floor(Math.random() * 0x7fffffff) + 1) >>> 0;
    var parts = [pbFixed32(2, destNum), pbBytes(4, dataPb), pbFixed32(6, pktId)];
    if (wantAck) parts.push(pbUint(10, 1));
    if (chNum > 0) parts.push(pbUint(3, chNum));
    return { bytes: pbBytes(1, concatU8(parts)), packetId: String(pktId) };
  }
  function parseDest(toStr) {
    if (toStr && toStr !== '^all') {
      var parsed = parseInt(String(toStr).replace(/^!/, ''), 16);
      if (!isNaN(parsed)) return parsed >>> 0;
    }
    return 0xffffffff;
  }
  function wrapMeshtasticSerial(pb) {
    var out = new Uint8Array(4 + pb.length);
    out[0] = 0x94; out[1] = 0xC3; out[2] = (pb.length >> 8) & 0xff; out[3] = pb.length & 0xff;
    out.set(pb, 4);
    return out;
  }
  function wrapMeshCoreFrame(payload) {
    var out = new Uint8Array(3 + payload.length);
    out[0] = 0x3C; out[1] = payload.length & 0xff; out[2] = (payload.length >> 8) & 0xff;
    out.set(payload, 3);
    return out;
  }

  function onIncomingBytes(chunk) {
    var merged = new Uint8Array(rxBuf.length + chunk.length);
    merged.set(rxBuf, 0);
    merged.set(chunk, rxBuf.length);
    rxBuf = merged;

    if (S.proto === 'meshtastic') {
      while (rxBuf.length >= 4) {
        var idx = -1;
        for (var i = 0; i < rxBuf.length - 1; i++) {
          if (rxBuf[i] === 0x94 && rxBuf[i + 1] === 0xC3) { idx = i; break; }
        }
        if (idx < 0) {
          var nl = rxBuf.indexOf(10);
          if (nl >= 0) {
            var dbg = textDec.decode(rxBuf.slice(0, nl)).trim();
            if (dbg) logRaw('DBG', dbg);
            rxBuf = rxBuf.slice(nl + 1);
            continue;
          }
          if (rxBuf.length > 512) rxBuf = rxBuf.slice(-4);
          break;
        }
        if (idx > 0) rxBuf = rxBuf.slice(idx);
        if (rxBuf.length < 4) break;
        var plen = (rxBuf[2] << 8) | rxBuf[3];
        if (plen > 1024) { rxBuf = rxBuf.slice(2); continue; }
        if (rxBuf.length < 4 + plen) break;
        var frame = rxBuf.slice(4, 4 + plen);
        rxBuf = rxBuf.slice(4 + plen);
        handleMeshtasticProtobuf(frame);
      }
      return;
    }

    if (S.proto === 'meshcore') {
      if (S.transport === 'ble') {
        rxBuf = new Uint8Array(0);
        handleMeshCorePayload(chunk);
        return;
      }
      while (rxBuf.length >= 3) {
        if (rxBuf[0] === 0x3E) {
          var mlen = rxBuf[1] | (rxBuf[2] << 8);
          if (mlen > 1024) { rxBuf = rxBuf.slice(1); continue; }
          if (rxBuf.length < 3 + mlen) break;
          var mpay = rxBuf.slice(3, 3 + mlen);
          rxBuf = rxBuf.slice(3 + mlen);
          handleMeshCorePayload(mpay);
          continue;
        }
        var nl2 = rxBuf.indexOf(10);
        if (nl2 >= 0) {
          var line = textDec.decode(rxBuf.slice(0, nl2)).trim();
          rxBuf = rxBuf.slice(nl2 + 1);
          if (line) {
            logRaw('RX', line);
            persistMessage({ protocol: 'meshcore', direction: 'rx', channel: '0', from_id: 'meshcore', from_name: 'MeshCore', to_id: '^all', body: line, snr: 0, rssi: 0 });
          }
        } else { break; }
      }
      return;
    }

    while (true) { // generic line-oriented serial / AT
      var nl3 = rxBuf.indexOf(10);
      if (nl3 < 0) break;
      var gline = textDec.decode(rxBuf.slice(0, nl3)).replace(/\r$/, '').trim();
      rxBuf = rxBuf.slice(nl3 + 1);
      if (gline) {
        logRaw('RX', gline);
        var trMatch = gline.match(/^(?:TRACE|ROUTE|PONG)\s*[: ]\s*(.+)$/i);
        if (trMatch) {
          parseGenericTracerouteLine(trMatch[1]);
        } else {
          persistMessage({ protocol: 'generic', direction: 'rx', channel: '0', from_id: 'radio', from_name: 'LoRa Radio', to_id: '^all', body: gline, snr: 0, rssi: 0 });
        }
      }
    }
  }

  function parseGenericTracerouteLine(rest) {
    var snrList = [];
    var snrMatch = rest.match(/SNR\s*[=:]\s*([-\d.,\s]+)/i);
    if (snrMatch) {
      snrMatch[1].split(/[,\s]+/).forEach(function (v) {
        var f = parseFloat(v);
        if (!isNaN(f)) snrList.push(r1(f));
      });
    }
    var pathPart = rest.replace(/(?:SNR|RSSI|RTT)\s*[=:]\s*[-\d.,a-zA-Z]+/gi, '').trim();
    var hops = pathPart.split(/\s*(?:->|=>|>|,)\s*/).map(function (s) { return s.trim(); }).filter(Boolean);
    if (!hops.length) return;
    var toId = hops[hops.length - 1];
    var fromId = hops.length > 1 ? hops[0] : 'local';
    var relays = hops.length > 2 ? hops.slice(1, -1) : [];
    var pend = pendingTraces['gen:' + toId] || pendingTraces['gen:*'];
    if (pend) { delete pendingTraces['gen:' + toId]; delete pendingTraces['gen:*']; }
    var rtt = pend ? Math.max(0, Date.now() - pend.sentAt) : 0;
    persistTraceroute({
      protocol: 'generic', from_id: fromId, to_id: toId,
      route_towards: relays, snr_towards: snrList, route_back: [], snr_back: [], rtt_ms: rtt
    });
  }

  function sendMeshCorePacket(payload) {
    return writeRaw(S.transport === 'usb' ? wrapMeshCoreFrame(payload) : payload);
  }
  function requestNextMeshCoreMsg() {
    sendMeshCorePacket(new Uint8Array([0x0A])).catch(function () {}); // CMD_SYNC_NEXT_MESSAGE
  }
  function mcStamp(payload, off) {
    return payload.length >= off + 4 ? String(new DataView(payload.buffer, payload.byteOffset + off, 4).getUint32(0, true)) : '';
  }

  function handleMeshCorePayload(payload) {
    if (!payload || payload.length === 0) return;
    var code = payload[0];
    logRaw('RX', 'MeshCore code=0x' + code.toString(16) + ' hex=' + hexStr(payload));
    if (code === 0x83) { requestNextMeshCoreMsg(); return; }
    if (code === 0x0A) { logRaw('SYS', 'MeshCore message queue synced (no more messages)'); return; }
    if (code === 0x06) { logRaw('SYS', 'MeshCore TX confirmed (RESP_CODE_SENT)'); return; }
    if (code === 0x01) {
      var errCode = payload.length > 1 ? payload[1] : 0;
      setConn(S.connected, 'MeshCore radio returned error code 0x' + errCode.toString(16));
      return;
    }
    if (code === 0x11 && payload.length > 11) { // CHANNEL_MSG_RECV_V3
      var snrV3 = ((payload[1] << 24) >> 24) / 4.0, chV3 = String(payload[4]);
      var txtV3 = textDec.decode(payload.slice(11)).replace(/\0/g, '').trim();
      if (txtV3) persistMessage({ protocol: 'meshcore', direction: 'rx', channel: chV3, from_id: 'meshcore-ch' + chV3, from_name: 'MeshCore Ch ' + chV3, to_id: '^all', body: txtV3, snr: snrV3, rssi: 0, packet_id: 'mc' + mcStamp(payload, 7) });
      requestNextMeshCoreMsg();
      return;
    }
    if (code === 0x08 && payload.length > 8) { // CHANNEL_MSG_RECV
      var chV2 = String(payload[1]);
      var txtV2 = textDec.decode(payload.slice(8)).replace(/\0/g, '').trim();
      if (txtV2) persistMessage({ protocol: 'meshcore', direction: 'rx', channel: chV2, from_id: 'meshcore-ch' + chV2, from_name: 'MeshCore Ch ' + chV2, to_id: '^all', body: txtV2, snr: 0, rssi: 0, packet_id: 'mc' + mcStamp(payload, 4) });
      requestNextMeshCoreMsg();
      return;
    }
    if (code === 0x10 && payload.length > 16) { // CONTACT_MSG_RECV_V3
      var snrDM = ((payload[1] << 24) >> 24) / 4.0;
      var pkHex = hexStr(payload.slice(4, 10)).replace(/\s+/g, '');
      var txtDM = textDec.decode(payload.slice(16)).replace(/\0/g, '').trim();
      if (txtDM) persistMessage({ protocol: 'meshcore', direction: 'rx', channel: 'DM', from_id: pkHex, from_name: 'MeshCore ' + pkHex.slice(0, 8), to_id: 'local', body: txtDM, snr: snrDM, rssi: 0, packet_id: 'mc' + mcStamp(payload, 12) });
      requestNextMeshCoreMsg();
      return;
    }
    if (code === 0x07 && payload.length > 13) { // CONTACT_MSG_RECV
      var pkHex2 = hexStr(payload.slice(1, 7)).replace(/\s+/g, '');
      var txtDM2 = textDec.decode(payload.slice(13)).replace(/\0/g, '').trim();
      if (txtDM2) persistMessage({ protocol: 'meshcore', direction: 'rx', channel: 'DM', from_id: pkHex2, from_name: 'MeshCore ' + pkHex2.slice(0, 8), to_id: 'local', body: txtDM2, snr: 0, rssi: 0, packet_id: 'mc' + mcStamp(payload, 9) });
      requestNextMeshCoreMsg();
      return;
    }
    if (code === 0x05 && payload.length > 2) { // SELF_INFO
      var info = textDec.decode(payload.slice(1)).replace(/[^\x20-\x7E]/g, ' ').trim();
      if (info) persistNode({ node_id: 'meshcore-self', short_name: 'MC', long_name: info.slice(0, 32), hardware: 'MeshCore', role: 'Companion', protocol: 'meshcore', lat: 0, lng: 0, battery: -1, snr: 0, rssi: 0 });
      requestNextMeshCoreMsg();
      return;
    }
    if (code === 0x89 && payload.length >= 12) { // PUSH_CODE_TRACE_DATA
      // Layout: [0x89, reserved(1), path_len(1), flags(1), tag(4 LE), auth(4 LE), path_hashes(path_len*hashSz), path_snrs(path_len), final_snr(1)]
      var pathLen = payload[2];
      var flags = payload[3];
      var hashSz = 1 << (flags & 0x03);
      var tag = new DataView(payload.buffer, payload.byteOffset + 4, 4).getUint32(0, true);
      var hashStart = 12;
      var hashBytes = pathLen * hashSz;
      var snrStart = hashStart + hashBytes;
      var knownIds = Object.keys(S.nodeNames || {});
      var hops = [];
      for (var h = 0; h < pathLen && hashStart + (h + 1) * hashSz <= payload.length; h++) {
        var hHex = hexStr(payload.slice(hashStart + h * hashSz, hashStart + (h + 1) * hashSz)).replace(/\s+/g, '').toLowerCase();
        var matched = knownIds.find(function (id) { return id.replace(/^!/, '').toLowerCase().indexOf(hHex) === 0; });
        hops.push(matched || ('#' + hHex.toUpperCase()));
      }
      var snrs = [];
      for (var s = 0; s < pathLen && snrStart + s < payload.length; s++) {
        snrs.push(r1(((payload[snrStart + s] << 24) >> 24) / 4.0));
      }
      var finalSnr = (snrStart + pathLen < payload.length) ? r1(((payload[snrStart + pathLen] << 24) >> 24) / 4.0) : null;
      var pendMc = pendingTraces['mc:' + tag];
      if (pendMc) delete pendingTraces['mc:' + tag];
      var rttMc = pendMc ? Math.max(0, Date.now() - pendMc.sentAt) : 0;
      var targetId = (pendMc && pendMc.to) || (hops.length ? hops[hops.length - 1] : 'meshcore-target');
      var relays = hops.length > 1 ? hops.slice(0, -1) : [];
      persistTraceroute({
        protocol: 'meshcore', from_id: 'meshcore-self', to_id: targetId,
        route_towards: relays, snr_towards: snrs,
        route_back: [], snr_back: finalSnr != null ? [finalSnr] : [], rtt_ms: rttMc
      });
      logRaw('RX', 'MeshCore TRACE tag=' + tag + ' hops=' + JSON.stringify(hops) + ' snr=' + JSON.stringify(snrs) + (finalSnr != null ? ' final=' + finalSnr + 'dB' : ''));
    }
  }

  // ---- transport I/O -----------------------------------------------------------------------------------------
  async function writeRaw(bytes) {
    if (S.transport === 'usb' && serialWriter) {
      await serialWriter.write(bytes);
      logRaw('TX', hexStr(bytes));
      return;
    }
    if (S.transport === 'ble' && bleWriteChar) {
      if (bleMode === 'meshtastic') {
        await bleWriteChar.writeValue(bytes);
      } else {
        for (var off = 0; off < bytes.length; off += 200) await bleWriteChar.writeValue(bytes.slice(off, off + 200));
      }
      logRaw('TX', hexStr(bytes));
      return;
    }
    throw new Error('No radio connected');
  }

  async function drainMeshtasticBLE() {
    if (!bleFromRadioChar) return;
    for (var i = 0; i < 64; i++) {
      var dv = await bleFromRadioChar.readValue();
      if (!dv || dv.byteLength === 0) break;
      handleMeshtasticProtobuf(new Uint8Array(dv.buffer, dv.byteOffset, dv.byteLength));
    }
  }

  async function requestConfig() {
    try {
      if (S.proto === 'meshtastic') {
        if (S.transport === 'usb' && serialWriter) {
          var wake = new Uint8Array(32);
          wake.fill(0xC3);
          await serialWriter.write(wake);
        }
        var cid = (Math.floor(Math.random() * 0x7fffffff) + 1) >>> 0;
        var pb = pbUint(3, cid);
        await writeRaw(S.transport === 'usb' ? wrapMeshtasticSerial(pb) : pb);
        if (S.transport === 'ble' && bleMode === 'meshtastic') await drainMeshtasticBLE();
      } else if (S.proto === 'meshcore') {
        await sendMeshCorePacket(new Uint8Array([0x01, 0x03, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x41, 0x72, 0x6B]));
      } else {
        await writeRaw(textEnc.encode('AT\r\n'));
      }
    } catch (e) {
      setConn(S.connected, 'Sync error: ' + e.message);
    }
  }

  async function openSerial(port, baud, silent) {
    await port.open({ baudRate: baud });
    serialPort = port;
    S.transport = 'usb';
    S.baud = baud;
    rxBuf = new Uint8Array(0);
    serialWriter = port.writable.getWriter();
    serialKeepReading = true;
    manualDisconnect = false;
    var info = {};
    try { info = port.getInfo() || {}; } catch (_) {}
    savePrefs({ transport: 'usb', proto: S.proto, baud: baud, autoconnect: true, usbVendorId: info.usbVendorId || 0, usbProductId: info.usbProductId || 0 });
    setConn(true, (silent ? 'Reconnected' : 'Connected') + ' over USB Serial at ' + baud + ' baud.');
    logRaw('SYS', 'USB Serial opened @ ' + baud + ' baud');
    (async function readLoop() {
      while (serialPort && serialPort.readable && serialKeepReading) {
        serialReader = serialPort.readable.getReader();
        try {
          while (true) {
            var res = await serialReader.read();
            if (res.done) break;
            if (res.value) onIncomingBytes(res.value);
          }
        } catch (err) {
          if (serialKeepReading) logRaw('ERR', 'Serial read: ' + err.message);
        } finally {
          try { serialReader.releaseLock(); } catch (_) {}
        }
      }
    })();
    await requestConfig();
  }

  async function openBLE(device, silent) {
    bleDevice = device;
    device.addEventListener('gattserverdisconnected', onBleDisconnected);
    bleServer = await device.gatt.connect();
    S.transport = 'ble';
    rxBuf = new Uint8Array(0);
    manualDisconnect = false;
    var svc = null;
    try {
      svc = await bleServer.getPrimaryService(MESHTASTIC_SVC);
      bleMode = 'meshtastic';
      S.proto = 'meshtastic';
      bleWriteChar = await svc.getCharacteristic(MESHTASTIC_TORADIO);
      bleFromRadioChar = await svc.getCharacteristic(MESHTASTIC_FROMRADIO);
      bleFromNumChar = await svc.getCharacteristic(MESHTASTIC_FROMNUM);
      await bleFromNumChar.startNotifications();
      bleFromNumChar.addEventListener('characteristicvaluechanged', function () { drainMeshtasticBLE().catch(function () {}); });
    } catch (_) {
      svc = await bleServer.getPrimaryService(NUS_SVC);
      bleMode = 'nus';
      bleWriteChar = await svc.getCharacteristic(NUS_RX);
      var txChar = await svc.getCharacteristic(NUS_TX);
      await txChar.startNotifications();
      txChar.addEventListener('characteristicvaluechanged', function (ev) {
        var v = ev.target.value;
        onIncomingBytes(new Uint8Array(v.buffer, v.byteOffset, v.byteLength));
      });
    }
    S.bleName = device.name || 'LoRa Node';
    savePrefs({ transport: 'ble', proto: S.proto, autoconnect: true, bleId: device.id || '', bleName: S.bleName });
    setConn(true, (silent ? 'Reconnected' : 'Connected') + ' over Bluetooth LE to ' + S.bleName + '.');
    logRaw('SYS', 'BLE connected: ' + S.bleName + ' (' + bleMode + ')');
    emit('proto', { proto: S.proto });
    await requestConfig();
  }

  var bleRetry = 0;
  function onBleDisconnected() {
    setConn(false, 'Bluetooth device disconnected.');
    S.transport = null;
    var p = loadPrefs();
    if (!manualDisconnect && p.autoconnect && p.transport === 'ble' && bleRetry < 5 && S.owner) {
      var delay = [2000, 5000, 10000, 20000, 30000][bleRetry++];
      setTimeout(function () { autoReconnect('ble-drop'); }, delay);
    }
  }

  function tryAcquireLock() {
    return new Promise(function (resolve) {
      if (!navigator.locks || !navigator.locks.request) { S.owner = true; resolve(true); return; }
      navigator.locks.request('ark-mesh-radio', { ifAvailable: true }, function (lock) {
        if (!lock) { S.owner = false; resolve(false); return; }
        S.owner = true;
        return new Promise(function (rel) {
          lockRelease = rel;
          resolve(true);
        });
      }).catch(function () { S.owner = true; resolve(true); });
    });
  }

  async function ensureOwner(takeOver) {
    if (S.owner === true) return true;
    S.owner = null;
    if (await tryAcquireLock()) return true;
    if (takeOver && bc) {
      await new Promise(function (resolve) {
        var done = false;
        function fin() { if (!done) { done = true; resolve(); } }
        releaseWaiters.push(fin);
        bc.postMessage({ type: 'release_radio' });
        setTimeout(fin, 700);
      });
      if (await tryAcquireLock()) return true;
    }
    return false;
  }

  function pickPort(ports, p) {
    if (!ports || !ports.length) return null;
    for (var i = 0; i < ports.length; i++) {
      var info = {};
      try { info = ports[i].getInfo() || {}; } catch (_) {}
      if (p.usbVendorId && info.usbVendorId === p.usbVendorId && (!p.usbProductId || info.usbProductId === p.usbProductId)) return ports[i];
    }
    return ports.length === 1 ? ports[0] : null;
  }

  async function autoReconnect() {
    var p = loadPrefs();
    if (!p.autoconnect || !p.transport || S.connected || S.busy) return false;
    if (!(await ensureOwner(onMeshPage()))) return false;
    S.proto = p.proto || S.proto;
    S.busy = true;
    try {
      if (p.transport === 'usb' && navigator.serial) {
        var port = pickPort(await navigator.serial.getPorts(), p);
        if (!port) return false;
        await openSerial(port, p.baud || S.baud, true);
        return true;
      }
      if (p.transport === 'ble' && navigator.bluetooth && navigator.bluetooth.getDevices) {
        var devs = await navigator.bluetooth.getDevices();
        var dev = null;
        for (var i = 0; i < devs.length; i++) if (devs[i].id === p.bleId) dev = devs[i];
        if (!dev && devs.length === 1) dev = devs[0];
        if (!dev) return false;
        await openBLE(dev, true);
        bleRetry = 0;
        return true;
      }
    } catch (e) {
      logRaw('ERR', 'Auto-reconnect failed: ' + e.message);
      try { if (serialPort && !S.connected) { await serialPort.close(); serialPort = null; } } catch (_) {}
    } finally {
      S.busy = false;
    }
    return false;
  }

  async function connectUSB(opts) {
    opts = opts || {};
    if (!('serial' in navigator)) throw new Error('Web Serial API is not supported in this browser. Open Ark on localhost in Chrome or Edge to connect via USB.');
    if (!(await ensureOwner(true))) throw new Error('Another Ark tab already controls the radio. Close it or use that tab.');
    if (S.connected) await disconnect(true);
    var port = await navigator.serial.requestPort();
    await openSerial(port, opts.baud || S.baud || 115200, false);
  }

  async function connectBLE() {
    if (!('bluetooth' in navigator)) throw new Error('Web Bluetooth API is not supported in this browser. Open Ark on localhost in Chrome or Edge to connect via Bluetooth.');
    if (!(await ensureOwner(true))) throw new Error('Another Ark tab already controls the radio. Close it or use that tab.');
    if (S.connected) await disconnect(true);
    var device = await navigator.bluetooth.requestDevice({
      filters: [{ services: [MESHTASTIC_SVC] }, { services: [NUS_SVC] }],
      optionalServices: [MESHTASTIC_SVC, NUS_SVC]
    });
    bleRetry = 0;
    await openBLE(device, false);
  }

  async function disconnect(keepPref) {
    manualDisconnect = true;
    if (!keepPref) savePrefs({ autoconnect: false });
    if (S.transport && S.proto === 'meshtastic') {
      try {
        var discPb = pbUint(4, 1);
        await writeRaw(S.transport === 'usb' ? wrapMeshtasticSerial(discPb) : discPb);
      } catch (_) {}
    }
    serialKeepReading = false;
    try { if (serialReader) await serialReader.cancel(); } catch (_) {}
    try { if (serialWriter) serialWriter.releaseLock(); } catch (_) {}
    try { if (serialPort) await serialPort.close(); } catch (_) {}
    try { if (bleDevice && bleDevice.gatt && bleDevice.gatt.connected) bleDevice.gatt.disconnect(); } catch (_) {}
    serialPort = null; serialReader = null; serialWriter = null;
    bleDevice = null; bleServer = null; bleWriteChar = null; bleFromRadioChar = null; bleFromNumChar = null;
    S.transport = null;
    S.myNodeNum = 0;
    setConn(false, 'Disconnected.');
    logRaw('SYS', 'Disconnected');
  }

  // ---- sending -----------------------------------------------------------------------------------------------
  function limitFor(proto) { return BYTE_LIMITS[proto] || 200; }

  async function sendText(opts) {
    var proto = opts.protocol || S.proto;
    var text = String(opts.text || '').trim();
    var ch = String(opts.channel == null || opts.channel === '' ? '0' : opts.channel).trim();
    var to = String(opts.to || '^all').trim();
    if (!text) throw new Error('Message is empty.');
    if (!S.connected) throw new Error('Connect a USB or Bluetooth radio before transmitting.');
    var bytes = textEnc.encode(text).length;
    if (bytes > limitFor(proto)) throw new Error('Message is ' + bytes + ' bytes; the ' + proto + ' limit is ' + limitFor(proto) + '.');
    var packetId = '';
    if (proto === 'meshtastic') {
      var built = buildMeshtasticToRadio(1, textEnc.encode(text), parseDest(to), parseInt(ch, 10) || 0, true);
      packetId = built.packetId;
      await writeRaw(S.transport === 'usb' ? wrapMeshtasticSerial(built.bytes) : built.bytes);
    } else if (proto === 'meshcore') {
      var txtBytes = textEnc.encode(text);
      var hdr = new Uint8Array(7 + txtBytes.length);
      hdr[0] = 0x03; hdr[1] = 0x00; hdr[2] = (parseInt(ch, 10) || 0) & 0xff;
      new DataView(hdr.buffer).setUint32(3, Math.floor(Date.now() / 1000) >>> 0, true);
      hdr.set(txtBytes, 7);
      await sendMeshCorePacket(hdr);
    } else {
      await writeRaw(textEnc.encode(text + '\r\n'));
    }
    var res = await persistMessage({
      protocol: proto, direction: 'tx', channel: ch,
      from_id: S.myNodeNum ? fmtNodeID(S.myNodeNum) : 'local', from_name: 'This Node',
      to_id: to, body: text, snr: 0, rssi: 0, packet_id: packetId, status: 'sent'
    });
    return { packetId: packetId, response: res };
  }

  async function sendTraceroute(targetId, customPathHex) {
    if (!S.connected) throw new Error('Connect a USB or Bluetooth radio before running a traceroute.');
    var target = String(targetId || '').trim();
    if (!target || target === '^all') throw new Error('Select a specific destination node for traceroute.');
    if (S.proto === 'meshtastic') {
      var destNum = parseDest(target);
      if (destNum === 0xffffffff) throw new Error('Invalid Meshtastic node ID (expected hex like !1234abcd).');
      var built = buildMeshtasticToRadio(70, new Uint8Array(0), destNum, 0, true, true);
      pendingTraces['mt:' + built.packetId] = { to: target, sentAt: Date.now() };
      await writeRaw(S.transport === 'usb' ? wrapMeshtasticSerial(built.bytes) : built.bytes);
      logRaw('TX', 'Meshtastic TRACEROUTE -> ' + target + ' (pkt ' + built.packetId + ')');
      return { protocol: 'meshtastic', id: built.packetId };
    }
    if (S.proto === 'meshcore') {
      // CMD_SEND_TRACE_PATH (0x24): [0x24, tag(4 LE), auth(4 LE), flags(1=0x00), path_hashes...]
      var pathBytes = [];
      var rawPath = String(customPathHex || '').trim();
      if (rawPath) {
        rawPath.split(/[\s,;>->]+/).forEach(function (tok) {
          var clean = tok.replace(/^0x|^!|^#/i, '').replace(/[^0-9a-fA-F]/g, '');
          for (var i = 0; i + 2 <= clean.length; i += 2) pathBytes.push(parseInt(clean.slice(i, i + 2), 16) & 0xff);
        });
      }
      if (!pathBytes.length) {
        var cleanT = target.replace(/^0x|^!|^#/i, '').replace(/[^0-9a-fA-F]/g, '');
        if (cleanT.length >= 2) pathBytes.push(parseInt(cleanT.slice(0, 2), 16) & 0xff);
      }
      if (!pathBytes.length) throw new Error('Provide a hex node ID or relay path (e.g. A1,B2) for MeshCore trace.');
      var tag = (Math.floor(Math.random() * 0x7fffffff) + 1) >>> 0;
      var buf = new Uint8Array(10 + pathBytes.length);
      buf[0] = 0x24;
      var dv = new DataView(buf.buffer);
      dv.setUint32(1, tag, true);
      dv.setUint32(5, 0, true); // auth_code = 0
      buf[9] = 0x00; // flags: 1-byte hop hashes
      for (var j = 0; j < pathBytes.length; j++) buf[10 + j] = pathBytes[j];
      pendingTraces['mc:' + tag] = { to: target, sentAt: Date.now() };
      await sendMeshCorePacket(buf);
      logRaw('TX', 'MeshCore TRACE tag=' + tag + ' path=' + hexStr(new Uint8Array(pathBytes)));
      return { protocol: 'meshcore', id: String(tag) };
    }
    // Generic serial / AT LoRa radio
    pendingTraces['gen:' + target] = { to: target, sentAt: Date.now() };
    pendingTraces['gen:*'] = { to: target, sentAt: Date.now() };
    await writeRaw(textEnc.encode('TRACE ' + target + '\r\n'));
    logRaw('TX', 'Generic TRACE ' + target);
    return { protocol: 'generic', id: target };
  }

  async function sendPosition(lat, lng) {
    if (!S.connected) throw new Error('Connect a radio before sharing your position.');
    if (S.proto !== 'meshtastic') throw new Error('Position sharing needs a Meshtastic radio.');
    var payload = concatU8([pbFixed32(1, Math.round(lat * 1e7)), pbFixed32(2, Math.round(lng * 1e7)), pbFixed32(4, Math.floor(Date.now() / 1000))]);
    var built = buildMeshtasticToRadio(3, payload, 0xffffffff, 0, false);
    await writeRaw(S.transport === 'usb' ? wrapMeshtasticSerial(built.bytes) : built.bytes);
    logRaw('TX', 'Meshtastic POSITION ' + lat.toFixed(5) + ',' + lng.toFixed(5));
    if (S.myNodeNum) touchNode(fmtNodeID(S.myNodeNum), { lat: lat, lng: lng, force: true });
  }

  function getPosition() {
    return new Promise(function (resolve) {
      var done = false;
      function fin(p) { if (!done) { done = true; resolve(p); } }
      if (navigator.geolocation) {
        navigator.geolocation.getCurrentPosition(
          function (pos) { fin({ lat: pos.coords.latitude, lng: pos.coords.longitude, src: 'device location' }); },
          function () { fin(null); },
          { timeout: 5000, maximumAge: 600000 });
      } else { fin(null); }
      setTimeout(function () { fin(null); }, 5500);
    }).then(function (p) {
      if (p) return p;
      var myId = S.myNodeNum ? fmtNodeID(S.myNodeNum) : '';
      return fetch('/api/mesh/state?limit=1').then(function (r) { return r.json(); }).then(function (d) {
        var n = (d.nodes || []).find(function (x) { return x.node_id === myId && (x.lat || x.lng); });
        return n ? { lat: n.lat, lng: n.lng, src: 'radio node position' } : null;
      }).catch(function () { return null; });
    });
  }

  // ---- host outbox: transmit messages queued by admin clients -------------------------------------------------
  async function pollOutbox() {
    if (!IS_HOST || S.owner !== true) return;
    try {
      var r = await fetch('/api/mesh/outbox?connected=' + (S.connected ? '1' : '0'));
      if (!r.ok) return;
      var d = await r.json();
      var items = (d && d.items) || [];
      for (var i = 0; i < items.length; i++) {
        var it = items[i];
        try {
          if (it.protocol !== S.proto) throw new Error('host radio is in ' + S.proto + ' mode, not ' + it.protocol);
          await sendText({ text: it.body, channel: it.channel, to: it.to_id, protocol: it.protocol });
          await postForm('/api/mesh/outbox/ack', { id: it.id, status: 'sent' });
        } catch (e) {
          await postForm('/api/mesh/outbox/ack', { id: it.id, status: 'failed', error: e.message });
        }
      }
    } catch (_) {}
  }

  // ---- lifecycle ---------------------------------------------------------------------------------------------
  window.ArkMesh = {
    state: S, on: on, connectUSB: connectUSB, connectBLE: connectBLE, disconnect: disconnect,
    requestConfig: requestConfig, sendText: sendText, sendTraceroute: sendTraceroute, sendPosition: sendPosition, getPosition: getPosition,
    refreshUnread: refreshUnread, limitFor: limitFor, fmtNodeID: fmtNodeID, autoReconnect: autoReconnect,
    setProto: function (p) { S.proto = p; savePrefs({ proto: p }); },
    setBaud: function (b) { S.baud = b; savePrefs({ baud: b }); },
    prefs: loadPrefs
  };

  if (navigator.serial) {
    navigator.serial.addEventListener('disconnect', function (e) {
      if (serialPort && e.target === serialPort) {
        serialKeepReading = false;
        serialPort = null; serialReader = null; serialWriter = null;
        S.transport = null;
        setConn(false, 'USB radio unplugged. It will reconnect automatically when plugged back in.');
        logRaw('SYS', 'USB radio unplugged');
      }
    });
    navigator.serial.addEventListener('connect', function () {
      setTimeout(function () { autoReconnect('usb-plug'); }, 800);
    });
  }

  document.addEventListener('DOMContentLoaded', function () {
    refreshUnread(true);
    setInterval(function () { refreshUnread(false); }, 15000);
    updateNavDot();
    // Re-open the last radio silently; retry a few times because the previous page may still be releasing the port.
    var tries = 0;
    (function attempt() {
      autoReconnect('page-load').then(function (ok) {
        var p = loadPrefs();
        if (!ok && !S.connected && p.autoconnect && tries++ < 3) setTimeout(attempt, [1500, 4000, 9000][tries - 1]);
      });
    })();
    if (IS_HOST) setInterval(pollOutbox, 3000);
    // A passive tab (radio owned elsewhere) periodically checks whether the owner tab has closed.
    setInterval(function () {
      if (S.owner === false && !S.connected) autoReconnect('owner-check');
    }, 8000);
  });
})();
