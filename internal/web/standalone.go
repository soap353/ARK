// standalone.go packages Ark's offline tools (Calculators, Remedy/Triage, LoRa Radio,
// and ZIM/Doc Reader) into self-contained single-file HTML apps that run straight from
// a phone or laptop with zero internet and no Ark server running.
//
// Opening /standalone/offline.html caches all four apps via a Service Worker for iPhone
// "Add to Home Screen" offline use; hitting /standalone/<app>.html directly downloads a
// standalone .html file (or opens it inline when ?inline=1 is passed).
package web

import (
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"ark/internal/fieldguide"
)

// handleStandaloneDownload serves self-contained single-file offline HTML web apps
// that work directly from disk/browser without Ark running.
func (s *Server) handleStandaloneDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isSettingEnabled("allow_standalone_downloads", true) {
		http.Error(w, "Forbidden: standalone offline app downloads are disabled in Settings.", http.StatusForbidden)
		return
	}

	name := strings.TrimPrefix(r.URL.Path, "/standalone/")
	inlineMode := r.URL.Query().Get("inline") == "1"

	if name == "manifest.json" {
		w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
		_, _ = w.Write([]byte(standaloneManifestJSON))
		return
	}
	if name == "sw.js" {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Service-Worker-Allowed", "/standalone/")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(standaloneSWJS))
		return
	}

	cssBytes, _ := embeddedFiles.ReadFile("static/ark.css")
	theme := validUITheme(s.fetchSettings()["ui_theme"])

	if name == "offline.html" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, standaloneOfflineHubHTML, template.HTMLEscapeString(theme), string(cssBytes))
		return
	}

	var title, filename, bodyHTML, extraHead, extraScripts string
	switch name {
	case "tools.html":
		title = "Ark Calculators & Morse Trainer (Standalone)"
		filename = "ark-calculators.html"
		var buf bytes.Buffer
		if tmpl, ok := s.templates["tools.html"]; ok {
			_ = tmpl.ExecuteTemplate(&buf, "content", PageData{Title: title, StandaloneAllowed: false})
		}
		bodyHTML = buf.String()

	case "field-guide.html":
		title = "Ark Remedy, Triage & Survival Flow Map (Standalone)"
		filename = "ark-remedy-triage.html"
		guide, _ := fieldguide.LoadGuide()
		if guide == nil {
			guide = &fieldguide.Guide{}
		}
		var buf bytes.Buffer
		if tmpl, ok := s.templates["field_guide.html"]; ok {
			_ = tmpl.ExecuteTemplate(&buf, "content", PageData{
				Title:             title,
				GuideRemedies:     guide.Remedies,
				GuideConditions:   guide.Conditions,
				StandaloneAllowed: false,
			})
		}
		bodyHTML = buf.String()
		// Pure client-side filtering for search, Remedy Type, and condition pills without a server.
		extraScripts = `<script>
(function(){
  var form = document.querySelector('#fg-remedy-panel form');
  var qIn = document.getElementById('fg-q');
  var kindSel = document.getElementById('fg-kind');
  var activeCond = '';
  var remedyCards = Array.prototype.slice.call(document.querySelectorAll('#fg-remedy-panel article.card'));
  remedyCards.forEach(function(card){
    var tags = [];
    card.querySelectorAll('a[href*="condition="]').forEach(function(a){
      try {
        var u = new URL(a.getAttribute('href'), 'http://local');
        var c = (u.searchParams.get('condition') || '').trim().toLowerCase();
        if (c) tags.push(c);
      } catch (e) {}
    });
    card.dataset.conds = ',' + tags.join(',') + ',';
    card.dataset.search = (card.textContent || '').toLowerCase();
  });
  function updatePillStyles(){
    document.querySelectorAll('#fg-remedy-panel section a[href^="/field-guide"]').forEach(function(a){
      var href = a.getAttribute('href') || '';
      var isReset = href === '/field-guide';
      if (isReset) {
        a.classList.toggle('badge-accent', !activeCond);
        return;
      }
      try {
        var u = new URL(href, 'http://local');
        var c = (u.searchParams.get('condition') || '').trim().toLowerCase();
        a.classList.toggle('badge-accent', !!activeCond && c === activeCond);
      } catch (e) {}
    });
  }
  function filterLocal(ev){
    if(ev) ev.preventDefault();
    var q = (qIn && qIn.value || '').trim().toLowerCase();
    var k = (kindSel && kindSel.value || 'all').trim().toLowerCase();
    remedyCards.forEach(function(card){
      var txt = card.dataset.search || '';
      var conds = card.dataset.conds || '';
      var okQ = !q || txt.indexOf(q) !== -1;
      var okK = (k === 'all' || !k) || txt.indexOf(k) !== -1;
      var okC = !activeCond || conds.indexOf(',' + activeCond + ',') !== -1;
      card.style.display = (okQ && okK && okC) ? 'flex' : 'none';
    });
    updatePillStyles();
  }
  if(form) form.addEventListener('submit', filterLocal);
  if(qIn) qIn.addEventListener('input', filterLocal);
  if(kindSel) kindSel.addEventListener('change', filterLocal);
  document.querySelectorAll('#fg-remedy-panel a[href^="/field-guide"]').forEach(function(a){
    a.addEventListener('click', function(ev){
      ev.preventDefault();
      var href = a.getAttribute('href') || '';
      if (href === '/field-guide') {
        activeCond = '';
        if (qIn) qIn.value = '';
        if (kindSel) kindSel.value = 'all';
      } else {
        try {
          var u = new URL(href, 'http://local');
          activeCond = (u.searchParams.get('condition') || '').trim().toLowerCase();
        } catch (e) { activeCond = ''; }
      }
      filterLocal();
    });
  });
})();
</script>`

	case "lora.html":
		title = "Ark LoRa Radio (Standalone)"
		filename = "ark-lora-radio.html"
		engJS, _ := embeddedFiles.ReadFile("static/mesh-engine.js")
		setJS, _ := embeddedFiles.ReadFile("static/mesh-settings.js")
		extraHead = `<script>window.ARK_STANDALONE = true; window.ARK_IS_LOCAL = true; window.ARK_IS_HOST = true;
window.arkEscapeHTML = function(s){ return String(s==null?'':s).replace(/[&<>"']/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];}); };
</script>`
		bodyHTML = standaloneLoRaHTML
		extraScripts = "<script>\n" + string(engJS) + "\n</script>\n<script>\n" + string(setJS) + "\n</script>\n" + standaloneLoRaScript

	case "network.html":
		title = "Ark Network Scanner (Standalone)"
		filename = "ark-network-scanner.html"
		extraHead = `<script>window.ARK_STANDALONE = true; window.ARK_IS_LOCAL = false;
window.arkEscapeHTML = function(s){ return String(s==null?'':s).replace(/[&<>"']/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];}); };
</script>`
		var buf bytes.Buffer
		if tmpl, ok := s.templates["network.html"]; ok {
			_ = tmpl.ExecuteTemplate(&buf, "content", PageData{Title: title, StandaloneAllowed: false})
		}
		bodyHTML = buf.String()

	case "library.html":
		title = "Ark Offline ZIM & Document Reader (Standalone)"
		filename = "ark-zim-reader.html"
		bodyHTML = standaloneLibraryHTML

	default:
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !inlineMode {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	}
	backLink := ""
	if inlineMode {
		backLink = `<a href="/standalone/offline.html" class="btn" style="min-height:30px;padding:0.15rem 0.65rem;font-size:12.5px;">&larr; All Offline Apps</a>`
	}
	sharedHead := `<script>window.ARK_STANDALONE = true;
if (!window.arkEscapeHTML) {
  window.arkEscapeHTML = function(s){ return String(s==null?'':s).replace(/[&<>"']/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c];}); };
}
</script>` + extraHead
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en" data-theme="%s">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<meta name="apple-mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-status-bar-style" content="black-translucent">
<link rel="manifest" href="/standalone/manifest.json">
<link rel="icon" type="image/png" href="/static/ark-logo.png?v=4">
<link rel="apple-touch-icon" href="/static/ark-logo.png?v=4">
<title>%s</title>
<style>%s
body{margin:0;padding:1.25rem;background:var(--color-bg);color:var(--color-text);}
.standalone-wrap{max-width:1120px;margin:0 auto;}
</style>
%s
</head>
<body>
<div class="standalone-wrap">
<div style="display:flex;justify-content:space-between;align-items:center;gap:0.75rem;flex-wrap:wrap;margin-bottom:0.85rem;font-size:13px;" class="secondary-text">
  <div style="display:flex;align-items:center;gap:0.6rem;flex-wrap:wrap;">%s<strong>%s</strong></div>
  <span>100%% Offline Standalone Web App &mdash; No Ark Server Required</span>
</div>
%s
</div>
%s
</body>
</html>`, template.HTMLEscapeString(theme), template.HTMLEscapeString(title), string(cssBytes), sharedHead, backLink, template.HTMLEscapeString(title), bodyHTML, extraScripts)
}

const standaloneManifestJSON = `{
  "name": "Ark Offline Apps",
  "short_name": "Ark Offline",
  "start_url": "/standalone/offline.html",
  "scope": "/standalone/",
  "display": "standalone",
  "background_color": "#F5F2EB",
  "theme_color": "#1B2E26",
  "icons": [
    { "src": "/static/ark-logo.png", "sizes": "512x512", "type": "image/png", "purpose": "any maskable" }
  ]
}`

const standaloneSWJS = `const CACHE_NAME = 'ark-offline-v3';
const ASSETS = [
  '/standalone/offline.html',
  '/standalone/manifest.json',
  '/standalone/tools.html?inline=1',
  '/standalone/field-guide.html?inline=1',
  '/standalone/lora.html?inline=1',
  '/standalone/network.html?inline=1',
  '/standalone/library.html?inline=1',
  '/static/ark-logo.png'
];
self.addEventListener('install', function(ev) {
  ev.waitUntil(caches.open(CACHE_NAME).then(function(c) { return c.addAll(ASSETS); }).then(function() { return self.skipWaiting(); }));
});
self.addEventListener('activate', function(ev) {
  ev.waitUntil(caches.keys().then(function(keys) {
    return Promise.all(keys.filter(function(k) { return k !== CACHE_NAME; }).map(function(k) { return caches.delete(k); }));
  }).then(function() { return self.clients.claim(); }));
});
self.addEventListener('fetch', function(ev) {
  if (ev.request.method !== 'GET') return;
  ev.respondWith(
    caches.match(ev.request).then(function(hit) {
      if (hit) return hit;
      return fetch(ev.request).then(function(res) {
        if (res && res.ok && ev.request.url.indexOf('/standalone/') !== -1) {
          var copy = res.clone();
          caches.open(CACHE_NAME).then(function(c) { c.put(ev.request, copy); });
        }
        return res;
      });
    })
  );
});`

const standaloneOfflineHubHTML = `<!DOCTYPE html>
<html lang="en" data-theme="%s">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<meta name="apple-mobile-web-app-capable" content="yes">
<meta name="apple-mobile-web-app-status-bar-style" content="black-translucent">
<meta name="apple-mobile-web-app-title" content="Ark Offline">
<link rel="manifest" href="/standalone/manifest.json">
<link rel="icon" type="image/png" href="/static/ark-logo.png?v=4">
<link rel="apple-touch-icon" href="/static/ark-logo.png?v=4">
<title>Ark Offline Apps (iPhone / PWA)</title>
<style>%s
body{margin:0;padding:1.25rem;background:var(--color-bg);color:var(--color-text);}
.hub{max-width:760px;margin:0 auto;}
</style>
</head>
<body>
<div class="hub">
  <div class="card">
    <div style="display:flex;justify-content:space-between;align-items:center;gap:0.75rem;flex-wrap:wrap;">
      <div style="display:flex;align-items:center;gap:0.75rem;flex-wrap:wrap;">
        <a href="/" id="hub-back-btn" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;" onclick="if(document.referrer&&document.referrer.indexOf(location.origin)===0&&history.length>1){event.preventDefault();history.back();}">&larr; Back</a>
        <div>
          <h1 style="margin:0;font-size:22px;">Ark Offline Apps</h1>
          <p class="secondary-text" style="margin:0.25rem 0 0;font-size:13.5px;">Run standalone tools on iPhone, Android, or desktop with zero internet and no Ark server.</p>
        </div>
      </div>
      <span id="pwa-status" class="badge">Checking offline cache...</span>
    </div>
    <div id="pwa-ios-hint" class="secondary-text" style="margin-top:0.75rem;padding:0.65rem 0.8rem;border-radius:6px;background:var(--color-bg);border:1px solid var(--color-border);font-size:13px;line-height:1.5;">
      <strong>iPhone / iPad:</strong> Once cached, tap Safari's <strong>Share</strong> button &rarr; <strong>Add to Home Screen</strong>. The app opens offline from your Home Screen with full JavaScript (no Files app needed).<br>
      <span style="font-size:12px;">For Bluetooth LoRa on iPhone, open this page in the free <strong>Bluefy</strong> browser.</span>
    </div>
  </div>

  <div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:0.85rem;">
    <div class="card" style="margin:0;">
      <h3 style="margin:0 0 0.25rem;">Calculators, Celestial &amp; Morse</h3>
      <p class="secondary-text" style="font-size:13px;margin:0 0 0.75rem;">Graphing, scientific, dosage, solar/battery, RF antenna, coordinates, units, star tracker, and Morse/NATO trainer.</p>
      <div style="display:flex;gap:0.5rem;flex-wrap:wrap;">
        <a href="/standalone/tools.html?inline=1" class="btn btn-primary" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">Open Offline</a>
        <a href="/standalone/tools.html" download="ark-calculators.html" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">&#8595; .html</a>
      </div>
    </div>
    <div class="card" style="margin:0;">
      <h3 style="margin:0 0 0.25rem;">Remedy, Triage &amp; Survival Flow Map</h3>
      <p class="secondary-text" style="font-size:13px;margin:0 0 0.75rem;">Searchable home/natural remedies plus interactive Triage, Trauma, and Survival flow maps with printable quick-sheets.</p>
      <div style="display:flex;gap:0.5rem;flex-wrap:wrap;">
        <a href="/standalone/field-guide.html?inline=1" class="btn btn-primary" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">Open Offline</a>
        <a href="/standalone/field-guide.html" download="ark-remedy-triage.html" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">&#8595; .html</a>
      </div>
    </div>
    <div class="card" style="margin:0;">
      <h3 style="margin:0 0 0.25rem;">LoRa Radio (USB / Bluetooth)</h3>
      <p class="secondary-text" style="font-size:13px;margin:0 0 0.75rem;">Meshtastic, MeshCore, and Generic LoRa messaging &amp; node discovery directly from your device.</p>
      <div style="display:flex;gap:0.5rem;flex-wrap:wrap;">
        <a href="/standalone/lora.html?inline=1" class="btn btn-primary" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">Open Offline</a>
        <a href="/standalone/lora.html" download="ark-lora-radio.html" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">&#8595; .html</a>
      </div>
    </div>
    <div class="card" style="margin:0;">
      <h3 style="margin:0 0 0.25rem;">Network Scanner</h3>
      <p class="secondary-text" style="font-size:13px;margin:0 0 0.75rem;">Browser LAN IP/port sweep, IPv4 subnet/CIDR calculator, and offline port &amp; MAC vendor lookup.</p>
      <div style="display:flex;gap:0.5rem;flex-wrap:wrap;">
        <a href="/standalone/network.html?inline=1" class="btn btn-primary" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">Open Offline</a>
        <a href="/standalone/network.html" download="ark-network-scanner.html" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">&#8595; .html</a>
      </div>
    </div>
    <div class="card" style="margin:0;">
      <h3 style="margin:0 0 0.25rem;">Offline ZIM &amp; Doc Reader</h3>
      <p class="secondary-text" style="font-size:13px;margin:0 0 0.75rem;">Open local <code>.zim</code>, <code>.html</code>, <code>.txt</code>, <code>.md</code>, or <code>.pdf</code> files directly in your browser.</p>
      <div style="display:flex;gap:0.5rem;flex-wrap:wrap;">
        <a href="/standalone/library.html?inline=1" class="btn btn-primary" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">Open Offline</a>
        <a href="/standalone/library.html" download="ark-zim-reader.html" class="btn" style="min-height:34px;padding:0.2rem 0.75rem;font-size:13px;">&#8595; .html</a>
      </div>
    </div>
  </div>
</div>
<script>
(function(){
  // Hide Back button when launched as an installed offline Home Screen PWA
  if (window.navigator.standalone || (window.matchMedia && window.matchMedia('(display-mode: standalone)').matches)) {
    var b = document.getElementById('hub-back-btn');
    if (b) b.style.display = 'none';
  }
  var st = document.getElementById('pwa-status');
  if (!('serviceWorker' in navigator)) {
    st.textContent = 'Offline cache unavailable in this browser context';
    return;
  }
  navigator.serviceWorker.register('/standalone/sw.js', { scope: '/standalone/' })
    .then(function(reg) {
      return navigator.serviceWorker.ready;
    })
    .then(function() {
      st.textContent = 'Cached & Ready Offline';
      st.className = 'badge badge-success';
    })
    .catch(function() {
      st.textContent = 'Direct offline download mode';
    });
})();
</script>
</body>
</html>`

const standaloneLoRaHTML = `
<div class="card">
  <div class="card-header" style="display:flex;justify-content:space-between;align-items:center;gap:1rem;flex-wrap:wrap;">
    <div>
      <h1 style="margin:0;">LoRa Radio (Standalone)</h1>
      <p class="secondary-text" style="margin:0.25rem 0 0;">Direct USB Serial &amp; Bluetooth LE client for Meshtastic, MeshCore, and Generic LoRa radios. Works completely offline.</p>
    </div>
    <span id="mesh-conn-badge" class="badge">Disconnected</span>
  </div>
  <div style="display:flex;gap:0.6rem;flex-wrap:wrap;align-items:flex-end;margin-top:0.85rem;">
    <div>
      <label for="mesh-proto" class="form-label" style="font-size:12px;margin-bottom:0.2rem;">Protocol</label>
      <select id="mesh-proto" class="form-control" style="min-height:38px;width:auto;">
        <option value="meshtastic">Meshtastic (Protobuf)</option>
        <option value="meshcore">MeshCore (Companion)</option>
        <option value="generic">Generic LoRa / Serial / AT</option>
      </select>
    </div>
    <div>
      <label for="mesh-baud" class="form-label" style="font-size:12px;margin-bottom:0.2rem;">USB Baud</label>
      <select id="mesh-baud" class="form-control" style="min-height:38px;width:auto;">
        <option value="115200" selected>115200</option>
        <option value="9600">9600</option>
        <option value="38400">38400</option>
        <option value="57600">57600</option>
      </select>
    </div>
    <button type="button" id="mesh-btn-usb" class="btn btn-primary" onclick="stConnectUSB()">Connect USB</button>
    <button type="button" id="mesh-btn-ble" class="btn btn-primary" onclick="stConnectBLE()">Connect Bluetooth</button>
    <button type="button" id="mesh-btn-disc" class="btn" style="display:none;" onclick="stDisconnect()">Disconnect</button>
    <button type="button" id="mesh-btn-sync" class="btn" style="display:none;" onclick="if(window.ArkMesh)window.ArkMesh.requestConfig()">Sync Nodes</button>
  </div>
  <div id="mesh-status-msg" class="secondary-text" style="font-size:13px;margin-top:0.6rem;"></div>
</div>

<div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(320px,1fr));gap:1rem;">
  <div class="card">
    <h2 style="margin:0 0 0.65rem;font-size:18px;">Messages</h2>
    <div id="st-feed" style="max-height:380px;min-height:180px;overflow-y:auto;display:flex;flex-direction:column;gap:0.5rem;padding:0.6rem;border:1px solid var(--color-border);border-radius:8px;background:var(--color-bg);margin-bottom:0.75rem;">
      <div class="secondary-text" style="text-align:center;padding:1.5rem;">Connect a USB or Bluetooth radio to send and receive messages.</div>
    </div>
    <form onsubmit="stSend(event)" style="display:flex;gap:0.5rem;flex-wrap:wrap;">
      <select id="st-ch" class="form-control" style="width:82px;min-height:38px;"><option value="0">Ch 0</option><option value="1">Ch 1</option><option value="2">Ch 2</option><option value="3">Ch 3</option></select>
      <input type="text" id="st-body" class="form-control" placeholder="Type LoRa message..." required style="flex:1;min-width:160px;min-height:38px;">
      <button type="submit" class="btn btn-primary" style="min-height:38px;">Send</button>
    </form>
  </div>
  <div class="card">
    <h2 style="margin:0 0 0.65rem;font-size:18px;">Discovered Nodes</h2>
    <div id="st-nodes" class="secondary-text" style="font-size:13.5px;">No nodes heard yet.</div>
  </div>
</div>`

const standaloneLoRaScript = `<script>
(function(){
  function esc(s){ return window.arkEscapeHTML ? window.arkEscapeHTML(s) : String(s||''); }
  function render(){
    var eng = window.ArkMesh;
    if(!eng) return;
    var badge = document.getElementById('mesh-conn-badge');
    var conn = !!eng.state.connected;
    if(badge){ badge.textContent = conn ? 'Connected' : 'Disconnected'; badge.className = 'badge ' + (conn ? 'badge-success' : ''); }
    document.getElementById('mesh-btn-disc').style.display = conn ? '' : 'none';
    document.getElementById('mesh-btn-sync').style.display = conn ? '' : 'none';
    document.getElementById('mesh-status-msg').textContent = eng.state.statusText || '';
    var feed = document.getElementById('st-feed');
    var msgs = eng.state.localMessages || [];
    if(msgs.length){
      feed.innerHTML = msgs.map(function(m){
        return '<div style="padding:0.45rem 0.65rem;border:1px solid var(--color-border);border-radius:6px;background:var(--color-surface);">' +
          '<div style="font-size:12px;" class="secondary-text"><strong>' + esc(m.from_name || m.from_id || (m.direction==='tx'?'You':'Node')) + '</strong> &middot; Ch ' + esc(m.channel||0) + ' &middot; ' + esc(m.created_at||'') + '</div>' +
          '<div style="font-size:14px;margin-top:2px;">' + esc(m.body) + '</div></div>';
      }).join('');
    }
    var nodesEl = document.getElementById('st-nodes');
    var nMap = eng.state.localNodes || {};
    var ids = Object.keys(nMap);
    if(ids.length){
      nodesEl.innerHTML = ids.map(function(id){
        var n = nMap[id];
        return '<div style="padding:0.45rem 0.6rem;border-bottom:1px solid var(--color-border);"><strong>' + esc(n.long_name || n.short_name || id) + '</strong> <span class="secondary-text">(' + esc(id) + ')</span></div>';
      }).join('');
    }
  }
  window.stConnectUSB = function(){ var e=window.ArkMesh; if(!e)return; e.setProto(document.getElementById('mesh-proto').value); e.setBaud(parseInt(document.getElementById('mesh-baud').value,10)||115200); e.connectUSB().then(render).catch(function(err){document.getElementById('mesh-status-msg').textContent=err.message;}); };
  window.stConnectBLE = function(){ var e=window.ArkMesh; if(!e)return; e.setProto(document.getElementById('mesh-proto').value); e.connectBLE().then(render).catch(function(err){document.getElementById('mesh-status-msg').textContent=err.message;}); };
  window.stDisconnect = function(){ if(window.ArkMesh) window.ArkMesh.disconnect().then(render); };
  window.stSend = function(ev){
    ev.preventDefault();
    var e = window.ArkMesh; var inp = document.getElementById('st-body');
    if(!e || !e.state.connected){ document.getElementById('mesh-status-msg').textContent='Connect a USB or Bluetooth radio first.'; return; }
    e.sendText({ text: inp.value.trim(), channel: document.getElementById('st-ch').value, to: '^all', protocol: document.getElementById('mesh-proto').value })
      .then(function(){ inp.value=''; render(); })
      .catch(function(err){ document.getElementById('mesh-status-msg').textContent = 'Send failed: ' + err.message; });
  };
  document.addEventListener('DOMContentLoaded', function(){ if(window.ArkMesh) window.ArkMesh.on(render); render(); });
})();
</script>`

// shortcut: Pure-JS ZIM reader parses ZIM v5/v6 header + URL/title pointers and renders uncompressed clusters natively;
// Zstd/LZMA2-compressed clusters display a clear notice pointing to Ark or Kiwix (upgrade path: bundle WASM zstd/xz decoder).
const standaloneLibraryHTML = `
<div class="card">
  <h1 style="margin:0 0 0.35rem;">Offline ZIM &amp; Document Reader</h1>
  <p class="secondary-text" style="margin:0 0 0.9rem;">Open any local <code>.zim</code> archive, <code>.html</code>, <code>.txt</code>, <code>.md</code>, or <code>.pdf</code> file directly in your browser with zero internet or server required.</p>
  <div style="display:flex;gap:0.6rem;flex-wrap:wrap;align-items:center;">
    <input type="file" id="st-file" accept=".zim,.html,.htm,.txt,.md,.pdf" class="form-control" style="max-width:360px;">
    <input type="search" id="st-search" class="form-control" placeholder="Search ZIM titles..." style="flex:1;min-width:200px;display:none;">
  </div>
  <div id="st-meta" class="secondary-text" style="font-size:13px;margin-top:0.6rem;"></div>
</div>
<div style="display:grid;grid-template-columns:minmax(220px,300px) 1fr;gap:1rem;align-items:start;">
  <div id="st-list-card" class="card" style="display:none;max-height:70vh;overflow-y:auto;">
    <div id="st-list" style="display:flex;flex-direction:column;gap:0.3rem;"></div>
  </div>
  <div class="card" style="padding:0;overflow:hidden;min-height:60vh;">
    <iframe id="st-frame" sandbox="allow-same-origin" style="width:100%;height:70vh;border:none;background:#fff;"></iframe>
  </div>
</div>
<script>
(function(){
  var fileInput = document.getElementById('st-file');
  var searchIn = document.getElementById('st-search');
  var metaEl = document.getElementById('st-meta');
  var listCard = document.getElementById('st-list-card');
  var listEl = document.getElementById('st-list');
  var frame = document.getElementById('st-frame');
  var zimState = null;
  var dec = new TextDecoder('utf-8');

  function u64(dv, off){ return Number(dv.getBigUint64(off, true)); }
  function u32(dv, off){ return dv.getUint32(off, true); }
  function u16(dv, off){ return dv.getUint16(off, true); }

  async function sliceDV(file, start, len){
    var buf = await file.slice(start, start + len).arrayBuffer();
    return new DataView(buf);
  }
  async function readEntry(st, idx){
    var ptrDV = await sliceDV(st.file, st.urlPtrPos + idx * 8, 8);
    var pos = u64(ptrDV, 0);
    var dv = await sliceDV(st.file, pos, 512);
    var mime = u16(dv, 0);
    var ns = String.fromCharCode(dv.getUint8(3));
    var off = 16;
    var isRedirect = (mime === 0xFFFF);
    var clusterIdx = 0, blobIdx = 0, redirectIdx = 0;
    if(isRedirect){ redirectIdx = u32(dv, 8); off = 12; }
    else { clusterIdx = u32(dv, 8); blobIdx = u32(dv, 12); off = 16; }
    var u8 = new Uint8Array(dv.buffer, dv.byteOffset + off);
    var z1 = u8.indexOf(0);
    var url = dec.decode(u8.subarray(0, z1 >= 0 ? z1 : 0));
    var rest = z1 >= 0 ? u8.subarray(z1 + 1) : new Uint8Array(0);
    var z2 = rest.indexOf(0);
    var title = dec.decode(rest.subarray(0, z2 >= 0 ? z2 : 0)) || url;
    return { idx: idx, mime: mime, ns: ns, isRedirect: isRedirect, redirectIdx: redirectIdx, clusterIdx: clusterIdx, blobIdx: blobIdx, url: url, title: title };
  }

  async function openZimEntry(entry){
    if(!zimState) return;
    if(entry.isRedirect){
      var target = await readEntry(zimState, entry.redirectIdx);
      return openZimEntry(target);
    }
    var cPtr = await sliceDV(zimState.file, zimState.clusterPtrPos + entry.clusterIdx * 8, 8);
    var cOff = u64(cPtr, 0);
    var hdr = await sliceDV(zimState.file, cOff, 1);
    var info = hdr.getUint8(0);
    var comp = info & 0x0F;
    var extended = (info & 0x10) !== 0;
    if(comp !== 0 && comp !== 1){
      var safeTitle = String(entry.title || '').replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
      frame.srcdoc = '<html><body style="font-family:system-ui;padding:1.5rem;"><h3>Compressed ZIM Cluster (type ' + comp + ')</h3><p>Article: <strong>' + safeTitle + '</strong></p><p>This ZIM uses Zstd/LZMA2 cluster compression. Open this ZIM in Ark (<code>/library</code>) to read compressed clusters natively.</p></body></html>';
      return;
    }
    var offSize = extended ? 8 : 4;
    var tbl = await sliceDV(zimState.file, cOff + 1 + entry.blobIdx * offSize, offSize * 2);
    var bStart = extended ? u64(tbl, 0) : u32(tbl, 0);
    var bEnd = extended ? u64(tbl, offSize) : u32(tbl, offSize);
    var blobBuf = await zimState.file.slice(cOff + 1 + bStart, cOff + 1 + bEnd).arrayBuffer();
    frame.srcdoc = dec.decode(blobBuf);
  }

  function renderEntries(entries){
    listEl.innerHTML = '';
    entries.slice(0, 120).forEach(function(e){
      var b = document.createElement('button');
      b.type = 'button'; b.className = 'btn';
      b.style.cssText = 'text-align:left;justify-content:flex-start;min-height:32px;padding:0.25rem 0.6rem;font-size:13px;';
      b.textContent = e.title;
      b.onclick = function(){ openZimEntry(e); };
      listEl.appendChild(b);
    });
  }

  fileInput.addEventListener('change', async function(){
    var f = fileInput.files && fileInput.files[0];
    if(!f) return;
    var ext = f.name.split('.').pop().toLowerCase();
    zimState = null;
    if(ext !== 'zim'){
      listCard.style.display = 'none';
      searchIn.style.display = 'none';
      metaEl.textContent = 'Opened ' + f.name + ' (' + (f.size/1024).toFixed(1) + ' KB)';
      if(ext === 'pdf'){ frame.removeAttribute('srcdoc'); frame.src = URL.createObjectURL(f); }
      else {
        var txt = await f.text();
        frame.srcdoc = (ext === 'html' || ext === 'htm') ? txt : '<pre style="font-family:system-ui;white-space:pre-wrap;padding:1.25rem;">' + txt.replace(/</g,'&lt;') + '</pre>';
      }
      return;
    }
    var dv = await sliceDV(f, 0, 80);
    if(u32(dv, 0) !== 72173914){ metaEl.textContent = 'Invalid ZIM header.'; return; }
    var count = u32(dv, 24);
    zimState = { file: f, count: count, urlPtrPos: u64(dv, 32), clusterPtrPos: u64(dv, 48), sample: [] };
    metaEl.textContent = f.name + ' · ' + count.toLocaleString() + ' entries · scanning initial index...';
    listCard.style.display = 'block';
    searchIn.style.display = 'block';
    var sample = [];
    var step = Math.max(1, Math.floor(count / 400));
    for(var i = 0; i < count && sample.length < 300; i += step){
      try {
        var e = await readEntry(zimState, i);
        if((e.ns === 'A' || e.ns === 'C') && e.title && !e.url.endsWith('.css') && !e.url.endsWith('.js') && !e.url.endsWith('.png')) sample.push(e);
      } catch(_){}
    }
    zimState.sample = sample;
    metaEl.textContent = f.name + ' · ' + count.toLocaleString() + ' total entries (' + sample.length + ' indexed for quick browsing)';
    renderEntries(sample);
  });

  searchIn.addEventListener('input', function(){
    if(!zimState) return;
    var q = searchIn.value.trim().toLowerCase();
    renderEntries(!q ? zimState.sample : zimState.sample.filter(function(e){ return e.title.toLowerCase().indexOf(q) !== -1; }));
  });
})();
</script>`
