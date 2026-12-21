// content_landrop.go handles Ark's local Bulletin Board & File Drop (/lan-drop, /api/lan-drop/*)
// plus connected LAN device tracking, host rename/ban/admin controls, and safe image previews.
package web

import (
	"context"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ark/internal/system"
)

func (s *Server) ensureLANDropTable() {
	if s.db == nil {
		return
	}
	_, _ = s.db.Exec(`
		CREATE TABLE IF NOT EXISTS lan_posts (
			id TEXT PRIMARY KEY,
			author TEXT NOT NULL DEFAULT 'Guest',
			category TEXT NOT NULL DEFAULT 'Note',
			message TEXT NOT NULL DEFAULT '',
			file_name TEXT NOT NULL DEFAULT '',
			file_rel TEXT NOT NULL DEFAULT '',
			file_size INTEGER NOT NULL DEFAULT 0,
			remote_addr TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_lan_posts_created ON lan_posts(created_at DESC);
	`)
	_, _ = s.db.Exec(`ALTER TABLE lan_posts ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`)
}

func extractHashtags(msg string) []string {
	var tags []string
	seen := make(map[string]bool)
	n := len(msg)
	for i := 0; i < n; i++ {
		if msg[i] != '#' {
			continue
		}
		if i > 0 {
			prev := msg[i-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' {
				continue
			}
		}
		j := i + 1
		if j >= n || !((msg[j] >= 'a' && msg[j] <= 'z') || (msg[j] >= 'A' && msg[j] <= 'Z')) {
			continue
		}
		for j < n && j-i-1 < 24 {
			c := msg[j]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
				j++
			} else {
				break
			}
		}
		tag := strings.ToLower(msg[i+1 : j])
		if tag != "" && !seen[tag] {
			seen[tag] = true
			tags = append(tags, tag)
		}
		i = j - 1
	}
	return tags
}

func (s *Server) listLANShareBaseURLs() []string {
	settings := s.fetchSettings()
	port := strings.TrimSpace(settings["port"])
	if port == "" {
		port = "8080"
	}
	scheme := "http"
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return []string{scheme + "://localhost:" + port}
	}
	seen := make(map[string]bool)
	var out []string
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil {
			continue
		}
		// Skip link-local 169.254.x.x
		if v4[0] == 169 && v4[1] == 254 {
			continue
		}
		u := fmt.Sprintf("%s://%s:%s", scheme, v4.String(), port)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	sort.Strings(out)
	if len(out) == 0 {
		out = append(out, scheme+"://localhost:"+port)
	}
	return out
}

func sanitizeLANDropFilename(raw string) string {
	// Normalize Windows backslashes so Linux/macOS strip directory segments identically.
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), `\`, `/`)
	base := path.Base(normalized)
	if base == "" || base == "." || base == ".." {
		return "upload.bin"
	}
	var sb strings.Builder
	for _, r := range base {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == ' ':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	res := strings.TrimSpace(sb.String())
	if res == "" || res == "." || res == ".." {
		return "upload.bin"
	}
	return res
}

// ---------------------------------------------------------------------------
// Feature #35: Offline Field & Reference Calculators (/tools)
// ---------------------------------------------------------------------------

func parsePostTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func formatPostAge(postTime, now time.Time, downtime system.DowntimeInfo) string {
	if postTime.IsZero() {
		return "now"
	}
	elapsed := now.Sub(postTime)
	if elapsed < 0 {
		elapsed = 0
	}
	// If the post predates the current startup, guarantee elapsed reflects at least the recorded offline downtime.
	if downtime.HasPrevious && downtime.Downtime > 0 && downtime.LastStartedAt != "" {
		if startedAt := parsePostTimestamp(downtime.LastStartedAt); !startedAt.IsZero() && !postTime.After(startedAt) {
			if elapsed < downtime.Downtime {
				elapsed = downtime.Downtime
			}
		}
	}
	mins := int(elapsed.Minutes())
	if mins < 2 {
		return "now"
	}
	if mins <= 59 {
		return fmt.Sprintf("%dm ago", mins)
	}
	hours := int(elapsed.Hours())
	if hours < 24 {
		return fmt.Sprintf("%dh ago", hours)
	}
	days := int(elapsed.Hours() / 24)
	return fmt.Sprintf("%dd ago", days)
}

func (s *Server) fetchLANDropPosts(limit int) []LANDropPostView {
	if s.db == nil {
		return nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	// Query downtime BEFORE opening rows so single-connection SQLite (SetMaxOpenConns(1)) never deadlocks.
	now := time.Now()
	downtime := system.GetDowntimeInfo(context.Background(), s.db)

	rows, err := s.db.Query(`
		SELECT id, author, category, message, file_name, file_rel, file_size, remote_addr, created_at, COALESCE(pinned, 0)
		FROM lan_posts
		ORDER BY COALESCE(pinned, 0) DESC, rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var posts []LANDropPostView
	for rows.Next() {
		var p LANDropPostView
		var fileRel, rawTS string
		var fileSize int64
		var pinnedInt int
		if err := rows.Scan(&p.ID, &p.Author, &p.Category, &p.Message, &p.FileName, &fileRel, &fileSize, &p.RemoteAddr, &rawTS, &pinnedInt); err != nil {
			continue
		}
		p.Pinned = pinnedInt == 1
		p.Tags = extractHashtags(p.Message)
		if p.RemoteAddr != "" {
			p.RemoteAddr = displayClientIP(p.RemoteAddr)
		}
		if t := parsePostTimestamp(rawTS); !t.IsZero() {
			p.CreatedAt = t.Local().Format("2006-01-02 15:04:05")
			p.CreatedAtUnix = t.Unix()
			p.AgeLabel = formatPostAge(t, now, downtime)
		} else {
			p.CreatedAt = rawTS
			p.AgeLabel = "now"
		}
		if fileRel != "" {
			p.FileURL = "/api/lan-drop/file/" + url.PathEscape(p.ID)
			p.FileSize = formatHumanBytes(fileSize)
			p.FileBytes = fileSize
		}
		posts = append(posts, p)
	}
	return posts
}

type lanClientRecord struct {
	Addr     string
	Device   string
	LastSeen time.Time
}

func clientHostFromReq(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return normalizeClientIP(host)
}

func detectDeviceKind(ua string) string {
	low := strings.ToLower(ua)
	switch {
	case strings.Contains(low, "iphone"):
		return "iPhone"
	case strings.Contains(low, "ipad"):
		return "iPad"
	case strings.Contains(low, "android"):
		return "Android"
	case strings.Contains(low, "windows"):
		return "Windows"
	case strings.Contains(low, "macintosh") || strings.Contains(low, "mac os"):
		return "Mac"
	case strings.Contains(low, "linux"):
		return "Linux"
	default:
		return "Device"
	}
}

func primaryHostLANIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	var fallback10, fallback172, fallbackOther string
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
			continue
		}
		v4 := ipNet.IP.To4()
		if v4 == nil || (v4[0] == 169 && v4[1] == 254) {
			continue
		}
		s := v4.String()
		switch {
		case v4[0] == 192 && v4[1] == 168:
			return s
		case v4[0] == 10 && fallback10 == "":
			fallback10 = s
		case v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31 && fallback172 == "":
			fallback172 = s
		case fallbackOther == "":
			fallbackOther = s
		}
	}
	if fallback10 != "" {
		return fallback10
	}
	if fallback172 != "" {
		return fallback172
	}
	return fallbackOther
}

func displayClientIP(raw string) string {
	ip := normalizeClientIP(raw)
	if ip == "" {
		return ""
	}
	if ip == "::1" || ip == "127.0.0.1" || ip == "localhost" {
		if lan := primaryHostLANIPv4(); lan != "" {
			return lan
		}
		return "127.0.0.1"
	}
	if parsed := net.ParseIP(ip); parsed != nil {
		if v4 := parsed.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ip
}

func isLoopbackAddr(addr string) bool {
	if addr == "" || addr == "127.0.0.1" || addr == "::1" || addr == "localhost" {
		return true
	}
	if lan := primaryHostLANIPv4(); lan != "" && addr == lan {
		return true
	}
	return false
}

func (s *Server) trackLANClient(r *http.Request) {
	addr := displayClientIP(clientHostFromReq(r))
	if addr == "" {
		return
	}
	now := time.Now()
	needDB := true
	if prevAny, ok := s.lanClients.Load(addr); ok {
		if prev, ok2 := prevAny.(lanClientRecord); ok2 && now.Sub(prev.LastSeen) < 30*time.Second {
			needDB = false
		}
	}
	s.lanClients.Store(addr, lanClientRecord{
		Addr:     addr,
		Device:   detectDeviceKind(r.UserAgent()),
		LastSeen: now,
	})
	if needDB && s.db != nil {
		nowStr := now.Format("2006-01-02 15:04:05")
		_, _ = s.db.Exec(`
			INSERT INTO lan_clients (ip, first_seen, last_seen)
			VALUES (?, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET last_seen = excluded.last_seen
		`, addr, nowStr, nowStr)
	}
}

func (s *Server) getLANClient(ip string) LANClientView {
	out := LANClientView{IP: ip}
	if s.db == nil || ip == "" {
		return out
	}
	var canRename, banned, isAdmin int
	_ = s.db.QueryRow(`
		SELECT ip, COALESCE(assigned_name, ''), can_rename, banned, COALESCE(is_admin, 0), COALESCE(blocked_features, ''), COALESCE(first_seen, ''), COALESCE(last_seen, '')
		FROM lan_clients WHERE ip = ?
	`, ip).Scan(&out.IP, &out.AssignedName, &canRename, &banned, &isAdmin, &out.BlockedFeatures, &out.FirstSeen, &out.LastSeen)
	out.CanRename = canRename == 1
	out.Banned = banned == 1
	out.IsAdmin = isAdmin == 1
	out.BlockedCount = len(parseBlockedFeatures(out.BlockedFeatures))
	hostIP := displayClientIP("127.0.0.1")
	out.IsHostIP = out.IP == hostIP || out.IP == "127.0.0.1" || out.IP == "::1"
	return out
}

func (s *Server) listAllLANClients() []LANClientView {
	if s.db == nil {
		return nil
	}
	hostIP := displayClientIP("127.0.0.1")
	rows, err := s.db.Query(`
		SELECT ip, COALESCE(assigned_name, ''), can_rename, banned, COALESCE(is_admin, 0), COALESCE(blocked_features, ''), COALESCE(first_seen, ''), COALESCE(last_seen, '')
		FROM lan_clients
		ORDER BY last_seen DESC, ip ASC
	`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []LANClientView
	for rows.Next() {
		var c LANClientView
		var canRename, banned, isAdmin int
		if rows.Scan(&c.IP, &c.AssignedName, &canRename, &banned, &isAdmin, &c.BlockedFeatures, &c.FirstSeen, &c.LastSeen) == nil {
			c.CanRename = canRename == 1
			c.Banned = banned == 1
			c.IsAdmin = isAdmin == 1
			c.BlockedCount = len(parseBlockedFeatures(c.BlockedFeatures))
			c.IsHostIP = c.IP == hostIP || c.IP == "127.0.0.1" || c.IP == "::1"
			out = append(out, c)
		}
	}
	return out
}

var (
	lanHostCache   sync.Map // ip -> string (resolved hostname or "")
	lanHostPending sync.Map // ip -> struct{}
)

func resolveLANHostnameAsync(ip string, isRemote bool) string {
	if ip == "" {
		return ""
	}
	if !isRemote {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			return strings.TrimSuffix(strings.TrimSpace(h), ".local")
		}
		return ""
	}
	if v, ok := lanHostCache.Load(ip); ok {
		return v.(string)
	}
	if _, loaded := lanHostPending.LoadOrStore(ip, struct{}{}); !loaded {
		go func(targetIP string) {
			defer lanHostPending.Delete(targetIP)
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			names, err := net.DefaultResolver.LookupAddr(ctx, targetIP)
			resolved := ""
			if err == nil && len(names) > 0 {
				h := strings.TrimSuffix(strings.TrimSpace(names[0]), ".")
				h = strings.TrimSuffix(h, ".local")
				if h != "" && h != targetIP {
					resolved = h
				}
			}
			lanHostCache.Store(targetIP, resolved)
		}(ip)
	}
	return ""
}

func (s *Server) buildConnectedDevices(posts []LANDropPostView) []LANDropDeviceView {
	assignedNames := make(map[string]string)
	if s.db != nil {
		if rows, err := s.db.Query(`SELECT ip, COALESCE(assigned_name, '') FROM lan_clients WHERE COALESCE(assigned_name, '') != ''`); err == nil {
			defer rows.Close()
			for rows.Next() {
				var ip, name string
				if rows.Scan(&ip, &name) == nil && ip != "" && name != "" {
					assignedNames[ip] = name
				}
			}
		}
	}

	byAddr := make(map[string]*LANDropDeviceView)
	ensure := func(addr string) *LANDropDeviceView {
		if d, ok := byAddr[addr]; ok {
			return d
		}
		remote := !isLoopbackAddr(addr)
		lbl := addr
		if !remote {
			lbl = "Host (" + addr + ")"
		}
		chosen := assignedNames[addr]
		if chosen == "" && !remote {
			chosen = "Host"
		}
		d := &LANDropDeviceView{
			Addr:       addr,
			Label:      lbl,
			ChosenName: chosen,
			DeviceName: resolveLANHostnameAsync(addr, remote),
			IsRemote:   remote,
		}
		byAddr[addr] = d
		return d
	}

	now := time.Now()
	s.lanClients.Range(func(_, val any) bool {
		rec, ok := val.(lanClientRecord)
		if !ok || now.Sub(rec.LastSeen) > 30*time.Minute {
			return true
		}
		d := ensure(rec.Addr)
		d.Online = now.Sub(rec.LastSeen) <= 5*time.Minute
		d.LastSeen = rec.LastSeen.Format("15:04:05")
		d.DeviceKind = rec.Device
		if d.DeviceName == "" {
			d.DeviceName = rec.Device
		}
		if d.IsRemote && rec.Device != "" {
			d.Label = rec.Device + " · " + rec.Addr
		} else if !d.IsRemote {
			d.Label = "Host (" + rec.Device + ")"
		}
		return true
	})

	for _, p := range posts {
		addr := strings.TrimSpace(p.RemoteAddr)
		if addr == "" {
			continue
		}
		d := ensure(addr)
		d.PostCount++
		if p.Author != "" && p.Author != "Guest" {
			if d.ChosenName == "" || d.ChosenName == "Host" {
				d.ChosenName = p.Author
			}
			if d.IsRemote && !strings.Contains(d.Label, p.Author) {
				d.Label = p.Author + " (" + addr + ")"
			}
		}
	}

	out := make([]LANDropDeviceView, 0, len(byAddr))
	for _, d := range byAddr {
		if d.ChosenName == "" {
			d.ChosenName = "Guest"
		}
		if d.DeviceName == "" {
			if d.DeviceKind != "" {
				d.DeviceName = d.DeviceKind
			} else {
				d.DeviceName = "Device"
			}
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsRemote != out[j].IsRemote {
			return out[i].IsRemote
		}
		if out[i].Online != out[j].Online {
			return out[i].Online
		}
		if out[i].PostCount != out[j].PostCount {
			return out[i].PostCount > out[j].PostCount
		}
		return out[i].Addr < out[j].Addr
	})
	return out
}

func (s *Server) handleLANDropPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.trackLANClient(r)
	enabled := s.isSettingEnabled("lan_drop_enabled", true)
	var posts []LANDropPostView
	var devices []LANDropDeviceView
	var clients []LANClientView
	if enabled {
		posts = s.fetchLANDropPosts(500)
		devices = s.buildConnectedDevices(posts)
		if s.isAdminRequest(r) {
			clients = s.listAllLANClients()
		}
	}
	clientIP := displayClientIP(clientHostFromReq(r))
	me := s.getLANClient(clientIP)
	downtime := system.GetDowntimeInfo(r.Context(), s.db)
	var lastStartedUnix int64
	if downtime.LastStartedAt != "" {
		if t := parsePostTimestamp(downtime.LastStartedAt); !t.IsZero() {
			lastStartedUnix = t.Unix()
		}
	}
	data := PageData{
		Title:            "LAN Drop & Bulletin Board",
		ActiveNav:        "lan-drop",
		LANDropEnabled:   enabled,
		LANDropPosts:     posts,
		ConnectedDevices: devices,
		LANClients:       clients,
		ClientAuthor:     me.AssignedName,
		ClientLocked:     me.AssignedName != "" && !me.CanRename,
		ClientCanRename:  me.CanRename,
		ClientBanned:     me.Banned,
		LastDowntimeSec:  int64(downtime.Downtime.Seconds()),
		LastStartedUnix:  lastStartedUnix,
		FlashMsg:         strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashErr:         strings.TrimSpace(r.URL.Query().Get("err")),
	}
	s.render(w, r, "lan_drop.html", data)
}

func (s *Server) handleAPILANDropPosts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	s.trackLANClient(r)
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "enabled": false, "error": "LAN Drop is disabled in Settings."})
		return
	}
	allPosts := s.fetchLANDropPosts(500)
	devices := s.buildConnectedDevices(allPosts)
	filterDev := strings.TrimSpace(r.URL.Query().Get("device"))
	posts := allPosts
	if filterDev == "remote" {
		posts = make([]LANDropPostView, 0)
		for _, p := range allPosts {
			if !isLoopbackAddr(strings.TrimSpace(p.RemoteAddr)) {
				posts = append(posts, p)
			}
		}
	} else if filterDev != "" {
		posts = make([]LANDropPostView, 0)
		for _, p := range allPosts {
			if strings.TrimSpace(p.RemoteAddr) == filterDev {
				posts = append(posts, p)
			}
		}
	}
	if posts == nil {
		posts = []LANDropPostView{}
	}
	me := s.getLANClient(displayClientIP(clientHostFromReq(r)))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"enabled":    true,
		"posts":      posts,
		"devices":    devices,
		"me":         me,
		"server_now": time.Now().Unix(),
	})
}

func (s *Server) handleAPILANDropPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	wantJSON := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") || r.URL.Query().Get("ajax") == "1"
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		if wantJSON {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "LAN Drop is disabled in Settings."})
		} else {
			http.Error(w, "LAN Drop is disabled in Settings.", http.StatusForbidden)
		}
		return
	}
	if s.db == nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	s.trackLANClient(r)
	s.ensureLANDropTable()

	remoteHost := displayClientIP(clientHostFromReq(r))
	clientInfo := s.getLANClient(remoteHost)
	if clientInfo.Banned {
		if wantJSON {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "You have been banned from posting by the host."})
		} else {
			http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("You have been banned from posting by the host."), http.StatusSeeOther)
		}
		return
	}

	const maxUploadBytes = 256 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	var author, category, message string
	var fileName, fileRel string
	var fileSize int64

	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(16 << 20); err != nil {
			if wantJSON {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid upload: " + err.Error()})
			} else {
				http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("Invalid upload: "+err.Error()), http.StatusSeeOther)
			}
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
		author = r.FormValue("author")
		category = r.FormValue("category")
		message = r.FormValue("message")

		if fh, hdr, ferr := r.FormFile("file"); ferr == nil && hdr != nil {
			defer fh.Close()
			if s.dataDir == "" {
				http.Error(w, "storage unavailable", http.StatusServiceUnavailable)
				return
			}
			dropDir := filepath.Join(s.dataDir, "landrop")
			if mkErr := os.MkdirAll(dropDir, 0o755); mkErr != nil {
				http.Error(w, "failed to prepare drop dir", http.StatusInternalServerError)
				return
			}
			fileName = sanitizeLANDropFilename(hdr.Filename)
			storedName := randomHex(8) + "_" + fileName
			destPath := filepath.Join(dropDir, storedName)
			dst, cerr := os.Create(destPath)
			if cerr != nil {
				http.Error(w, "failed to save uploaded file", http.StatusInternalServerError)
				return
			}
			nWritten, cpyErr := io.Copy(dst, fh)
			_ = dst.Close()
			if cpyErr != nil {
				_ = os.Remove(destPath)
				http.Error(w, "failed to write uploaded file", http.StatusInternalServerError)
				return
			}
			fileRel = storedName
			fileSize = nWritten
		}
	} else {
		_ = r.ParseForm()
		author = r.FormValue("author")
		category = r.FormValue("category")
		message = r.FormValue("message")
	}

	author = strings.TrimSpace(author)
	if len(author) > 64 {
		author = author[:64]
	}
	if clientInfo.AssignedName != "" && !clientInfo.CanRename {
		author = clientInfo.AssignedName
	} else if author == "" {
		if clientInfo.AssignedName != "" {
			author = clientInfo.AssignedName
		} else {
			author = "Guest"
		}
	}
	category = strings.TrimSpace(category)
	switch strings.ToLower(category) {
	case "alert":
		category = "Alert"
	case "question":
		category = "Question"
	case "file":
		category = "File"
	default:
		if fileRel != "" && strings.TrimSpace(category) == "" {
			category = "File"
		} else {
			category = "Note"
		}
	}
	message = strings.TrimSpace(message)
	if len(message) > 10000 {
		message = message[:10000]
	}
	if message == "" && fileRel == "" {
		if wantJSON {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Enter a message or attach a file."})
		} else {
			http.Redirect(w, r, "/lan-drop?err="+url.QueryEscape("Enter a message or attach a file."), http.StatusSeeOther)
		}
		return
	}

	id := randomHex(8)
	now := time.Now()
	nowRFC := now.Format(time.RFC3339)
	nowDisplay := now.Format("2006-01-02 15:04:05")
	if _, err := s.db.Exec(`
		INSERT INTO lan_posts (id, author, category, message, file_name, file_rel, file_size, remote_addr, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, id, author, category, message, fileName, fileRel, fileSize, remoteHost, nowRFC); err != nil {
		if fileRel != "" && s.dataDir != "" {
			_ = os.Remove(filepath.Join(s.dataDir, "landrop", filepath.Base(fileRel)))
		}
		http.Error(w, "failed to save post: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if remoteHost != "" && author != "Guest" && (clientInfo.AssignedName == "" || clientInfo.CanRename) {
		_, _ = s.db.Exec(`
			INSERT INTO lan_clients (ip, assigned_name, can_rename, first_seen, last_seen)
			VALUES (?, ?, 0, ?, ?)
			ON CONFLICT(ip) DO UPDATE SET assigned_name = excluded.assigned_name, can_rename = 0, last_seen = excluded.last_seen
		`, remoteHost, author, nowDisplay, nowDisplay)
		if clientInfo.CanRename {
			_, _ = s.db.Exec(`UPDATE lan_posts SET author = ? WHERE remote_addr = ?`, author, remoteHost)
		}
	}

	if wantJSON {
		post := LANDropPostView{
			ID:            id,
			Author:        author,
			Category:      category,
			Message:       message,
			FileName:      fileName,
			RemoteAddr:    remoteHost,
			CreatedAt:     nowDisplay,
			CreatedAtUnix: now.Unix(),
			AgeLabel:      "now",
		}
		if fileRel != "" {
			post.FileURL = "/api/lan-drop/file/" + url.PathEscape(id)
			post.FileSize = formatHumanBytes(fileSize)
			post.FileBytes = fileSize
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "post": post})
		return
	}
	http.Redirect(w, r, "/lan-drop?msg="+url.QueryEscape("Posted to LAN board."), http.StatusSeeOther)
}

func (s *Server) handleAPILANDropHostRename(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	name := strings.TrimSpace(r.FormValue("name"))
	if len(name) > 64 {
		name = name[:64]
	}
	if ip == "" || name == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Enter both an IP address and a new name.")
		return
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, assigned_name, can_rename, first_seen, last_seen)
		VALUES (?, ?, 0, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET assigned_name = excluded.assigned_name, can_rename = 0
	`, ip, name, nowDisplay, nowDisplay)
	_, _ = s.db.Exec(`UPDATE lan_posts SET author = ? WHERE remote_addr = ?`, name, ip)
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Renamed %s to %s.", ip, name))
}

func (s *Server) handleAPILANDropHostAllowRename(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Missing client IP.")
		return
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, can_rename, first_seen, last_seen)
		VALUES (?, 1, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET can_rename = 1
	`, ip, nowDisplay, nowDisplay)
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("%s can change their name on their next post.", ip))
}

func (s *Server) handleAPILANDropHostBan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := normalizeClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/lan-drop", "err", "Missing client IP.")
		return
	}
	banVal := 0
	if strings.TrimSpace(r.FormValue("banned")) == "1" {
		banVal = 1
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, banned, first_seen, last_seen)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET banned = excluded.banned
	`, ip, banVal, nowDisplay, nowDisplay)
	if banVal == 1 {
		redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Banned %s from posting.", ip))
		return
	}
	redirectWithQuery(w, r, "/lan-drop", "msg", fmt.Sprintf("Unbanned %s.", ip))
}

func (s *Server) handleAPILANClientAdmin(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ip := displayClientIP(strings.TrimSpace(r.FormValue("ip")))
	if ip == "" || s.db == nil {
		redirectWithQuery(w, r, "/system", "err", "Missing client IP.")
		return
	}
	hostIP := displayClientIP("127.0.0.1")
	if ip == hostIP || ip == "127.0.0.1" || ip == "::1" {
		redirectWithQuery(w, r, "/system", "err", "Cannot modify admin status for the physical host.")
		return
	}
	adminVal := 0
	if strings.TrimSpace(r.FormValue("is_admin")) == "1" {
		adminVal = 1
	}
	nowDisplay := time.Now().Format("2006-01-02 15:04:05")
	_, _ = s.db.Exec(`
		INSERT INTO lan_clients (ip, is_admin, first_seen, last_seen)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET is_admin = excluded.is_admin
	`, ip, adminVal, nowDisplay, nowDisplay)
	if adminVal == 1 {
		redirectWithQuery(w, r, "/system", "msg", fmt.Sprintf("Granted admin access to %s.", ip))
		return
	}
	redirectWithQuery(w, r, "/system", "msg", fmt.Sprintf("Revoked admin access from %s.", ip))
}

func (s *Server) handleAPILANDropDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "LAN Drop is disabled in Settings."})
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	if id == "" || s.db == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing post id"})
		return
	}
	var fileRel string
	_ = s.db.QueryRow(`SELECT file_rel FROM lan_posts WHERE id = ?`, id).Scan(&fileRel)
	_, _ = s.db.Exec(`DELETE FROM lan_posts WHERE id = ?`, id)
	if fileRel != "" && s.dataDir != "" {
		safeBase := filepath.Base(fileRel)
		if safeBase != "" && safeBase != "." && safeBase != ".." {
			_ = os.Remove(filepath.Join(s.dataDir, "landrop", safeBase))
		}
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json") || r.URL.Query().Get("ajax") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	http.Redirect(w, r, "/lan-drop", http.StatusSeeOther)
}

func (s *Server) handleAPILANDropFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.isSettingEnabled("lan_drop_enabled", true) {
		http.Error(w, "LAN Drop is disabled in Settings.", http.StatusForbidden)
		return
	}
	id := filepath.Base(strings.TrimPrefix(r.URL.Path, "/api/lan-drop/file/"))
	if id == "" || id == "." || id == ".." || s.db == nil || s.dataDir == "" {
		http.NotFound(w, r)
		return
	}
	var fileName, fileRel string
	if err := s.db.QueryRow(`SELECT file_name, file_rel FROM lan_posts WHERE id = ?`, id).Scan(&fileName, &fileRel); err != nil || fileRel == "" {
		http.NotFound(w, r)
		return
	}
	fullPath := filepath.Join(s.dataDir, "landrop", filepath.Base(fileRel))
	if _, err := os.Stat(fullPath); err != nil {
		http.NotFound(w, r)
		return
	}
	dispName := sanitizeLANDropFilename(fileName)
	if r.URL.Query().Get("preview") == "1" {
		s.serveLANDropImagePreview(w, r, fullPath, dispName)
		return
	}
	if r.URL.Query().Get("inline") == "1" {
		s.serveLANDropInlinePreview(w, r, fullPath, dispName)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
	http.ServeFile(w, r, fullPath)
}

func (s *Server) serveLANDropInlinePreview(w http.ResponseWriter, r *http.Request, fullPath, dispName string) {
	ext := strings.ToLower(filepath.Ext(dispName))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(fullPath))
	}
	switch ext {
	case ".mp4", ".webm", ".mov", ".ogv", ".m4v", ".mp3", ".wav", ".ogg", ".m4a", ".flac", ".aac", ".pdf":
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
		http.ServeFile(w, r, fullPath)
		return
	case ".txt", ".md", ".log", ".csv", ".json":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
		http.ServeFile(w, r, fullPath)
		return
	default:
		http.Error(w, "Inline preview not supported for this file type", http.StatusUnsupportedMediaType)
		return
	}
}

func (s *Server) serveLANDropImagePreview(w http.ResponseWriter, r *http.Request, fullPath, dispName string) {
	ext := strings.ToLower(filepath.Ext(dispName))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(fullPath))
	}
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".avif":
	default:
		http.Error(w, "Not an image", http.StatusUnsupportedMediaType)
		return
	}

	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	// Check image dimensions before decoding to prevent decompression-bomb OOM (cap at 25 MP).
	cfg, _, cfgErr := image.DecodeConfig(f)
	_, _ = f.Seek(0, io.SeekStart)
	var src image.Image
	var decErr error
	if cfgErr == nil && int64(cfg.Width)*int64(cfg.Height) <= 25_000_000 {
		src, _, decErr = image.Decode(f)
	} else {
		decErr = fmt.Errorf("skip full decode")
	}
	if decErr != nil {
		// Sandboxed fallback for browser-native formats not decoded by Go stdlib (e.g. .webp/.avif).
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, strings.ReplaceAll(dispName, `"`, "")))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.ServeFile(w, r, fullPath)
		return
	}

	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	const maxW = 480
	dst := src
	if srcW > maxW && srcH > 0 {
		dstW := maxW
		dstH := (srcH * dstW) / srcW
		if dstH < 1 {
			dstH = 1
		}
		scaled := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + (y*srcH)/dstH
			for x := 0; x < dstW; x++ {
				sx := b.Min.X + (x*srcW)/dstW
				scaled.Set(x, y, src.At(sx, sy))
			}
		}
		dst = scaled
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_ = jpeg.Encode(w, dst, &jpeg.Options{Quality: 72})
}

func (s *Server) handleAPILANDropPin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	if id == "" || s.db == nil {
		writeJSONError(w, http.StatusBadRequest, "missing post id")
		return
	}
	s.ensureLANDropTable()
	var pinned int
	err := s.db.QueryRow(`UPDATE lan_posts SET pinned = CASE WHEN COALESCE(pinned, 0) = 1 THEN 0 ELSE 1 END WHERE id = ? RETURNING pinned`, id).Scan(&pinned)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "post not found")
		return
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "pinned": pinned == 1})
		return
	}
	http.Redirect(w, r, "/lan-drop", http.StatusSeeOther)
}
