// security.go wraps every incoming HTTP request in Ark's defense-in-depth middleware.
//
// In order, WrapWithSecurity checks:
//   1. Standard browser security headers (nosniff, SAMEORIGIN framing, Referrer-Policy).
//   2. CSRF protection on every state-changing request (POST/PUT/DELETE/PATCH).
//   3. For remote LAN devices: whether LAN browsing is enabled, LAN passcode/allowlist
//      verification, per-client feature blocks set by the host, and write rate limits.
package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// LANAllowlistEntry represents an IP address approved via LAN passcode or Settings.
type LANAllowlistEntry struct {
	IP        string `json:"ip"`
	Label     string `json:"label"`
	CreatedAt string `json:"created_at"`
}

type rateBucket struct {
	count   int
	resetAt time.Time
}

type ipRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]rateBucket
}

func newIPRateLimiter() *ipRateLimiter {
	return &ipRateLimiter{buckets: make(map[string]rateBucket)}
}

func (l *ipRateLimiter) allow(key string, limit int, window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.buckets) > 1024 {
		for k, v := range l.buckets {
			if now.After(v.resetAt) {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok || now.After(b.resetAt) {
		l.buckets[key] = rateBucket{count: 1, resetAt: now.Add(window)}
		return true
	}
	if b.count >= limit {
		return false
	}
	b.count++
	l.buckets[key] = b
	return true
}

func (l *ipRateLimiter) recordFailure(key string, maxFailures int, window time.Duration) bool {
	return !l.allow(key, maxFailures, window)
}

func (l *ipRateLimiter) isBlocked(key string, maxFailures int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok || time.Now().After(b.resetAt) {
		return false
	}
	return b.count >= maxFailures
}

func (l *ipRateLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.buckets, key)
	l.mu.Unlock()
}

func (s *Server) ensureSecurityTables() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS lan_allowlist (
			ip TEXT PRIMARY KEY,
			label TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS lan_clients (
			ip TEXT PRIMARY KEY,
			assigned_name TEXT NOT NULL DEFAULT '',
			can_rename INTEGER NOT NULL DEFAULT 0,
			banned INTEGER NOT NULL DEFAULT 0,
			is_admin INTEGER NOT NULL DEFAULT 0,
			blocked_features TEXT NOT NULL DEFAULT '',
			first_seen DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_seen DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`)
	_, _ = s.db.Exec(`ALTER TABLE lan_clients ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0`)
	_, _ = s.db.Exec(`ALTER TABLE lan_clients ADD COLUMN blocked_features TEXT NOT NULL DEFAULT ''`)
	// Migrate any legacy loopback "::1" entries to the host's IPv4 address.
	if hostIP := displayClientIP("::1"); hostIP != "" && hostIP != "::1" {
		var oldName, firstSeen, lastSeen string
		var canRename, banned int
		if err := s.db.QueryRow(`SELECT COALESCE(assigned_name,''), can_rename, banned, COALESCE(first_seen,''), COALESCE(last_seen,'') FROM lan_clients WHERE ip = '::1'`).Scan(&oldName, &canRename, &banned, &firstSeen, &lastSeen); err == nil {
			_, _ = s.db.Exec(`
				INSERT INTO lan_clients (ip, assigned_name, can_rename, banned, first_seen, last_seen)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(ip) DO UPDATE SET
					assigned_name = CASE WHEN assigned_name = '' THEN excluded.assigned_name ELSE assigned_name END
			`, hostIP, oldName, canRename, banned, firstSeen, lastSeen)
			_, _ = s.db.Exec(`DELETE FROM lan_clients WHERE ip = '::1'`)
		}
		_, _ = s.db.Exec(`UPDATE lan_posts SET remote_addr = ? WHERE remote_addr = '::1'`, hostIP)
	}
}

func hashPasscode(pin, salt string) string {
	sum := sha256.Sum256([]byte(salt + ":" + pin))
	return hex.EncodeToString(sum[:])
}

func (s *Server) setLANPasscode(pin string) error {
	salt := randomHex(12)
	h := hashPasscode(pin, salt)
	return s.saveSettings(map[string]string{
		"lan_passcode_salt": salt,
		"lan_passcode_hash": h,
	})
}

func (s *Server) verifyLANPasscode(pin string) bool {
	cfg := s.fetchSettings()
	salt := cfg["lan_passcode_salt"]
	want := cfg["lan_passcode_hash"]
	if want == "" {
		return false
	}
	got := hashPasscode(pin, salt)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *Server) isLANPasscodeRequired() bool {
	if !s.isSettingEnabled("lan_passcode_enabled", false) {
		return false
	}
	cfg := s.fetchSettings()
	return cfg["lan_passcode_hash"] != ""
}

func normalizeClientIP(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4.String()
		}
		return ip.String()
	}
	return host
}

func (s *Server) isIPAllowlisted(ip string) bool {
	ip = normalizeClientIP(ip)
	if s.db == nil || ip == "" {
		return false
	}
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM lan_allowlist WHERE ip = ? LIMIT 1`, ip).Scan(&exists)
	return err == nil && exists == 1
}

func (s *Server) addIPToAllowlist(ip, label string) {
	ip = normalizeClientIP(ip)
	if s.db == nil || ip == "" {
		return
	}
	s.ensureSecurityTables()
	_, _ = s.db.Exec(`
		INSERT INTO lan_allowlist (ip, label, created_at)
		VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(ip) DO UPDATE SET label = CASE WHEN excluded.label != '' THEN excluded.label ELSE lan_allowlist.label END
	`, ip, label)
}

func (s *Server) removeIPFromAllowlist(ip string) {
	ip = normalizeClientIP(ip)
	if s.db == nil || ip == "" {
		return
	}
	s.ensureSecurityTables()
	_, _ = s.db.Exec(`DELETE FROM lan_allowlist WHERE ip = ?`, ip)
}

func (s *Server) clearAllowlist() {
	if s.db == nil {
		return
	}
	s.ensureSecurityTables()
	_, _ = s.db.Exec(`DELETE FROM lan_allowlist`)
}

func (s *Server) listAllowlistEntries() []LANAllowlistEntry {
	if s.db == nil {
		return nil
	}
	s.ensureSecurityTables()
	rows, err := s.db.Query(`SELECT ip, label, created_at FROM lan_allowlist ORDER BY created_at DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LANAllowlistEntry
	for rows.Next() {
		var e LANAllowlistEntry
		if err := rows.Scan(&e.IP, &e.Label, &e.CreatedAt); err == nil {
			out = append(out, e)
		}
	}
	return out
}

func isLoopbackOriginOrHost(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// WrapWithSecurity adds HTTP security headers, local CSRF origin checks, LAN toggle enforcement,
// optional LAN passcode allowlist gating, and remote rate-limiting.
func (s *Server) WrapWithSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[Ark] Panic recovered on %s %s: %v", r.Method, r.URL.Path, rec)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		// 1. Standard browser security headers
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Referrer-Policy", "same-origin")

		s.trackLANClient(r)
		isLocal := isLocalRequest(r)

		// 2. CSRF protection on all state-changing requests (local host and remote LAN).
		if rejectCrossSiteMutation(w, r, isLocal) {
			return
		}

		// 3. Remote LAN checks (single SQLite settings lookup per request).
		if !isLocal {
			cfg := s.fetchSettings()
			if !isSettingMapEnabled(cfg, "lan_enabled", true) {
				http.Error(w, "Forbidden: LAN browsing is disabled in Settings.", http.StatusForbidden)
				return
			}

			path := r.URL.Path
			// Static files, healthz, login, and peer endpoints stay reachable even before PIN unlock.
			isExempt := strings.HasPrefix(path, "/static/") || path == "/healthz" || path == "/lan-auth" ||
				path == "/api/peers/catalog" || path == "/api/peers/download"

			if !isExempt && isSettingMapEnabled(cfg, "lan_passcode_enabled", false) && cfg["lan_passcode_hash"] != "" {
				if !s.isIPAllowlisted(clientHostFromReq(r)) {
					if strings.HasPrefix(path, "/api/") {
						writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "LAN passcode required"})
						return
					}
					http.Redirect(w, r, "/lan-auth?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
					return
				}
			}

			// Enforce per-client feature blocks configured by the host in /system -> Connected IPs.
			if !isExempt {
				if featureKey := featureKeyForPath(path); featureKey != "" && s.blockedFeaturesForReq(r)[featureKey] {
					if strings.HasPrefix(path, "/api/") {
						writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "Access to this feature is restricted by the host."})
						return
					}
					http.Error(w, "Forbidden: access to this feature is restricted by the host.", http.StatusForbidden)
					return
				}
			}

			if s.rejectRemoteRateLimit(w, r) {
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// rejectCrossSiteMutation blocks browser-initiated cross-site POST/PUT/DELETE/PATCH requests.
// Returns true if the request was rejected and a 403 response has already been written.
func rejectCrossSiteMutation(w http.ResponseWriter, r *http.Request, isLocal bool) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodPut && r.Method != http.MethodDelete && r.Method != http.MethodPatch {
		return false
	}
	fetchSite := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	if fetchSite == "cross-site" {
		http.Error(w, "Forbidden: cross-site state change rejected.", http.StatusForbidden)
		return true
	}
	if fetchSite == "same-origin" {
		return false
	}
	matchesHost := func(rawURL string) bool {
		if isLocal {
			return isLoopbackOriginOrHost(rawURL)
		}
		parsed, err := url.Parse(rawURL)
		return err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, strings.TrimSpace(r.Host))
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if origin == "null" || !matchesHost(origin) {
			http.Error(w, "Forbidden: cross-origin state change rejected.", http.StatusForbidden)
			return true
		}
	} else if referer := strings.TrimSpace(r.Header.Get("Referer")); referer != "" && !matchesHost(referer) {
		http.Error(w, "Forbidden: cross-origin state change rejected.", http.StatusForbidden)
		return true
	}
	return false
}

// rejectRemoteRateLimit caps remote LAN write/AI bursts to 20 requests per minute per client IP.
func (s *Server) rejectRemoteRateLimit(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	bucket := ""
	switch r.URL.Path {
	case "/api/lan-drop/post":
		bucket = "ld:"
	case "/api/ai/chat":
		bucket = "ai:"
	case "/api/maps/pins":
		bucket = "pin:"
	default:
		return false
	}
	if !s.lanRateLimiter.allow(bucket+clientHostFromReq(r), 20, time.Minute) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "Rate limit exceeded. Try again in a minute."})
		return true
	}
	return false
}

func parseBlockedFeatures(csv string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(csv, ",") {
		k := strings.TrimSpace(strings.ToLower(part))
		if k != "" {
			out[k] = true
		}
	}
	return out
}

func featureKeyForPath(p string) string {
	switch {
	case p == "/library" || strings.HasPrefix(p, "/read/") || strings.HasPrefix(p, "/media/") || strings.HasPrefix(p, "/view/media/") || strings.HasPrefix(p, "/api/media/stream/") || strings.HasPrefix(p, "/api/media/peer-stream/") || p == "/api/media/probe" || p == "/api/media/prepare" || strings.HasPrefix(p, "/api/media/cache/") || strings.HasPrefix(p, "/peer/") || strings.HasPrefix(p, "/peer-view/") || strings.HasPrefix(p, "/api/zim/") || p == "/get-content" || p == "/opds" || strings.HasPrefix(p, "/opds/") || strings.HasPrefix(p, "/api/library/") || strings.HasPrefix(p, "/api/kiwix/"):
		return "library"
	case p == "/maps" || strings.HasPrefix(p, "/maps/tiles/") || strings.HasPrefix(p, "/maps/files/") || strings.HasPrefix(p, "/tiles/") || strings.HasPrefix(p, "/api/maps/"):
		return "maps"
	case p == "/ask" || strings.HasPrefix(p, "/api/ai/"):
		return "ask"
	case p == "/tools" || p == "/network" || strings.HasPrefix(p, "/api/network/") || p == "/calendar" || strings.HasPrefix(p, "/api/calendar/"):
		return "tools"
	case p == "/field-guide":
		return "field-guide"
	case p == "/lan-drop" || strings.HasPrefix(p, "/api/lan-drop/"):
		return "lan-drop"
	case p == "/mesh" || strings.HasPrefix(p, "/api/mesh/"):
		return "mesh"
	case strings.HasPrefix(p, "/a/") || strings.HasPrefix(p, "/api/apps/"):
		return "apps"
	case strings.HasPrefix(p, "/standalone/"):
		return "standalone"
	default:
		return ""
	}
}

func (s *Server) blockedFeaturesForReq(r *http.Request) map[string]bool {
	if isLocalRequest(r) || s.db == nil || r == nil {
		return nil
	}
	rawHost := clientHostFromReq(r)
	if rawHost == "" {
		return nil
	}
	ip := displayClientIP(rawHost)
	var csv string
	if err := s.db.QueryRow(`SELECT COALESCE(blocked_features, '') FROM lan_clients WHERE ip = ? OR ip = ? LIMIT 1`, ip, rawHost).Scan(&csv); err != nil || strings.TrimSpace(csv) == "" {
		return nil
	}
	return parseBlockedFeatures(csv)
}

func (s *Server) handleAPILANClientPermissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = r.ParseForm()
	rawIP := strings.TrimSpace(r.FormValue("ip"))
	if net.ParseIP(rawIP) == nil {
		redirectWithQuery(w, r, "/system", "err", "Invalid client IP address.")
		return
	}
	ip := normalizeClientIP(rawIP)
	allowedKeys := map[string]bool{
		"library": true, "maps": true, "ask": true, "tools": true,
		"field-guide": true, "lan-drop": true, "mesh": true, "apps": true, "standalone": true,
	}
	var blocked []string
	seen := make(map[string]bool)
	for _, raw := range r.Form["block"] {
		k := strings.TrimSpace(strings.ToLower(raw))
		if allowedKeys[k] && !seen[k] {
			seen[k] = true
			blocked = append(blocked, k)
		}
	}
	csv := strings.Join(blocked, ",")
	if s.db != nil {
		nowStr := time.Now().Format("2006-01-02 15:04:05")
		_, _ = s.db.Exec(`
			INSERT INTO lan_clients (ip, blocked_features, first_seen, last_seen)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET blocked_features = excluded.blocked_features
		`, ip, csv, nowStr, nowStr)
	}
	redirectWithQuery(w, r, "/system", "msg", "Updated feature permissions for "+ip+".")
}

func (s *Server) handleLANAuth(w http.ResponseWriter, r *http.Request) {
	if isLocalRequest(r) || !s.isLANPasscodeRequired() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	nextURL := sanitizeLocalRedirect(r.URL.Query().Get("next"))
	if nextURL == "" {
		nextURL = "/"
	}
	ip := clientHostFromReq(r)
	errMsg := ""

	if r.Method == http.MethodPost {
		if f := sanitizeLocalRedirect(r.FormValue("next")); f != "" {
			nextURL = f
		}
		if s.pinFailLimiter.isBlocked("pin:"+ip, 5) {
			w.WriteHeader(http.StatusTooManyRequests)
			errMsg = "Too many failed attempts. Please wait 5 minutes and try again."
		} else {
			pin := strings.TrimSpace(r.FormValue("passcode"))
			if s.verifyLANPasscode(pin) {
				s.pinFailLimiter.reset("pin:" + ip)
				s.addIPToAllowlist(ip, detectDeviceKind(r.UserAgent()))
				http.Redirect(w, r, nextURL, http.StatusSeeOther)
				return
			}
			s.pinFailLimiter.recordFailure("pin:"+ip, 5, 5*time.Minute)
			w.WriteHeader(http.StatusUnauthorized)
			errMsg = "Incorrect passcode."
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	errHTML := ""
	if errMsg != "" {
		errHTML = `<div style="color:#B91C1C;background:#FEE2E2;padding:0.65rem 0.85rem;border-radius:6px;margin-bottom:0.9rem;font-size:14px;">` + html.EscapeString(errMsg) + `</div>`
	}
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>Ark LAN Access</title>
  <link rel="stylesheet" href="/static/ark.css">
</head>
<body style="display:flex;align-items:center;justify-content:center;min-height:100vh;padding:1.5rem;">
  <div class="card" style="max-width:420px;width:100%%;">
    <h1 style="margin:0 0 0.35rem;font-size:22px;">Ark LAN Access</h1>
    <p class="secondary-text" style="margin:0 0 1rem;font-size:14px;">Enter the host passcode to unlock access for your device (<code>%s</code>).</p>
    %s
    <form action="/lan-auth" method="POST" style="display:flex;flex-direction:column;gap:0.85rem;">
      <input type="hidden" name="next" value="%s">
      <input type="password" name="passcode" class="form-control" placeholder="Enter LAN Passcode" autofocus required>
      <button type="submit" class="btn btn-primary">Unlock Device</button>
    </form>
  </div>
</body>
</html>`, html.EscapeString(ip), errHTML, html.EscapeString(nextURL))
}

func (s *Server) handleSettingsAllowlistRemove(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := strings.TrimSpace(r.FormValue("ip"))
	if ip != "" {
		s.removeIPFromAllowlist(ip)
	}
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Removed "+ip+" from trusted LAN allowlist."), http.StatusSeeOther)
}

func (s *Server) handleSettingsAllowlistAdd(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	rawIP := strings.TrimSpace(r.FormValue("ip"))
	parsed := net.ParseIP(rawIP)
	if parsed == nil {
		http.Redirect(w, r, "/settings?err="+url.QueryEscape("Invalid IP address: "+rawIP), http.StatusSeeOther)
		return
	}
	ip := normalizeClientIP(rawIP)
	label := strings.TrimSpace(r.FormValue("label"))
	if label == "" {
		label = "Manual"
	}
	s.addIPToAllowlist(ip, label)
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Added "+ip+" to trusted LAN allowlist."), http.StatusSeeOther)
}

func (s *Server) handleSettingsAllowlistClear(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.clearAllowlist()
	http.Redirect(w, r, "/settings?msg="+url.QueryEscape("Revoked all trusted LAN devices."), http.StatusSeeOther)
}
