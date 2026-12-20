// sites.go lets the Ark host create, edit, upload, configure, and run custom
// static HTML/CSS/JS websites inside lightweight nginx:alpine containers.
//
// Security design:
//   - Every management endpoint (/api/sites/*) is host-only (s.localOnly).
//   - Site files live under <dataDir>/apps/sites/<sanitized-id>/ and are mounted
//     read-only (:ro) into nginx:alpine at /usr/share/nginx/html.
//   - safeSiteFilePath strictly rejects path traversal, symlinks, null bytes, and escapes.
package web

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"ark/internal/apps"
)

const (
	maxSiteEditorBytes = 4 << 20  // 4 MiB per text file edit
	maxSiteUploadBytes = 16 << 20 // 16 MiB per uploaded asset
	maxSiteFileCount   = 200
)

type siteFileEntry struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	SizeStr  string `json:"size_str"`
	Editable bool   `json:"editable"`
}

func (s *Server) siteDirForID(id string) (string, error) {
	cleanID := apps.SanitizeCustomAppID(id)
	if cleanID == "" || cleanID != id {
		return "", fmt.Errorf("invalid site id")
	}
	base, err := filepath.Abs(filepath.Join(s.dataDir, "apps", "sites"))
	if err != nil {
		return "", err
	}
	dir := filepath.Clean(filepath.Join(base, cleanID))
	if !strings.HasPrefix(dir, base+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid site directory")
	}
	return dir, nil
}

func safeSiteFilePath(siteDir, relPath string) (string, string, error) {
	rel := strings.TrimSpace(strings.ReplaceAll(relPath, "\\", "/"))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || strings.ContainsRune(rel, 0) || strings.HasPrefix(rel, "..") {
		return "", "", fmt.Errorf("invalid file path")
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", fmt.Errorf("invalid path segment %q", seg)
		}
	}
	absSite, err := filepath.Abs(siteDir)
	if err != nil {
		return "", "", err
	}
	full := filepath.Clean(filepath.Join(absSite, filepath.FromSlash(rel)))
	if !strings.HasPrefix(full, absSite+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path escapes site directory")
	}
	// Reject existing symlinks anywhere along the path inside siteDir (including parent directories).
	cur := absSite
	for _, seg := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, seg)
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("symlinks are not permitted")
		}
	}
	return full, rel, nil
}

func isEditableSiteFile(rel string) bool {
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".html", ".htm", ".css", ".js", ".mjs", ".json", ".svg", ".txt", ".md", ".xml", ".yaml", ".yml", ".csv":
		return true
	default:
		return false
	}
}

func starterSiteFiles(name, desc, templateKind string) map[string]string {
	safeName := strings.ReplaceAll(strings.ReplaceAll(name, "<", "&lt;"), ">", "&gt;")
	safeDesc := strings.ReplaceAll(strings.ReplaceAll(desc, "<", "&lt;"), ">", "&gt;")
	if safeDesc == "" {
		safeDesc = "Hosted locally on Ark."
	}

	switch templateKind {
	case "dashboard":
		return map[string]string{
			"index.html": fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s</title>
  <link rel="stylesheet" href="style.css">
</head>
<body>
  <main class="wrap">
    <header class="top">
      <h1>%s</h1>
      <p>%s</p>
    </header>
    <section class="grid">
      <div class="card"><h3>Status</h3><p id="status-val">Online</p></div>
      <div class="card"><h3>Local Time</h3><p id="clock-val">--:--</p></div>
      <div class="card"><h3>Quick Counter</h3><p><span id="count-val">0</span> <button id="inc-btn">+1</button></p></div>
    </section>
  </main>
  <script src="app.js"></script>
</body>
</html>
`, safeName, safeName, safeDesc),
			"style.css": `body { margin: 0; font-family: system-ui, sans-serif; background: #F5F2EB; color: #1C1F1D; }
.wrap { max-width: 900px; margin: 0 auto; padding: 2rem 1.25rem; }
.top { border-bottom: 1px solid #D6CFC2; padding-bottom: 1rem; margin-bottom: 1.5rem; }
.top h1 { margin: 0 0 0.35rem; font-family: Georgia, serif; }
.top p { margin: 0; color: #525B54; }
.grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 1rem; }
.card { background: #FDFBF7; border: 1px solid #D6CFC2; border-radius: 8px; padding: 1.1rem; }
.card h3 { margin: 0 0 0.4rem; font-size: 14px; color: #525B54; text-transform: uppercase; letter-spacing: 0.04em; }
.card p { margin: 0; font-size: 22px; font-weight: 700; }
button { background: #C25E28; color: #FDFBF7; border: none; border-radius: 6px; padding: 0.3rem 0.7rem; font-size: 14px; cursor: pointer; }
`,
			"app.js": `function tickClock() {
  var el = document.getElementById('clock-val');
  if (el) el.textContent = new Date().toLocaleTimeString();
}
tickClock();
setInterval(tickClock, 1000);
var n = 0;
var btn = document.getElementById('inc-btn');
if (btn) btn.addEventListener('click', function() {
  n++;
  document.getElementById('count-val').textContent = String(n);
});
`,
		}
	case "landing":
		return map[string]string{
			"index.html": fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s</title>
  <link rel="stylesheet" href="style.css">
</head>
<body>
  <main class="hero">
    <span class="tag">Local Network Site</span>
    <h1>%s</h1>
    <p class="lead">%s</p>
    <button id="hello-btn" type="button">Test JavaScript</button>
    <p id="hello-out" class="note"></p>
  </main>
  <script src="app.js"></script>
</body>
</html>
`, safeName, safeName, safeDesc),
			"style.css": `body { margin: 0; min-height: 100vh; display: grid; place-items: center; font-family: system-ui, sans-serif; background: #F5F2EB; color: #1C1F1D; }
.hero { max-width: 580px; padding: 2.25rem; text-align: center; }
.tag { display: inline-block; font-size: 12px; font-weight: 700; letter-spacing: 0.06em; text-transform: uppercase; color: #C25E28; margin-bottom: 0.6rem; }
h1 { margin: 0 0 0.6rem; font-family: Georgia, serif; font-size: 2.2rem; }
.lead { margin: 0 0 1.4rem; color: #525B54; line-height: 1.6; }
button { background: #1B2E26; color: #F5F2EB; border: none; border-radius: 8px; padding: 0.65rem 1.25rem; font-size: 15px; font-weight: 600; cursor: pointer; }
button:hover { background: #243D32; }
.note { margin-top: 1rem; font-size: 13.5px; color: #2E6F40; min-height: 1.4em; }
`,
			"app.js": `var btn = document.getElementById('hello-btn');
if (btn) btn.addEventListener('click', function() {
  document.getElementById('hello-out').textContent = 'Running locally at ' + location.href;
});
`,
		}
	default: // blank
		return map[string]string{
			"index.html": fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>%s</title>
  <link rel="stylesheet" href="style.css">
</head>
<body>
  <h1>%s</h1>
  <p>%s</p>
  <script src="app.js"></script>
</body>
</html>
`, safeName, safeName, safeDesc),
			"style.css": `body { font-family: system-ui, sans-serif; max-width: 760px; margin: 2rem auto; padding: 0 1.25rem; line-height: 1.6; }
`,
			"app.js": `console.log('Site loaded.');
`,
		}
	}
}

func (s *Server) handleAPISiteCreate(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	redirectBase := "/"
	if strings.TrimSpace(r.FormValue("redirect")) == "/" {
		redirectBase = "/"
	}
	name := strings.TrimSpace(r.FormValue("name"))
	desc := strings.TrimSpace(r.FormValue("description"))
	tplKind := strings.TrimSpace(r.FormValue("template"))
	proxyMode := strings.TrimSpace(r.FormValue("proxy_mode"))
	if proxyMode != "port" {
		proxyMode = "path"
	}
	if name == "" {
		redirectWithQuery(w, r, redirectBase, "err", "Website name is required.")
		return
	}
	id := apps.SanitizeCustomAppID("site-" + name)
	if id == "" || id == "site" {
		redirectWithQuery(w, r, redirectBase, "err", "Website name must contain at least 2 alphanumeric characters.")
		return
	}
	siteDir, err := s.siteDirForID(id)
	if err != nil {
		redirectWithQuery(w, r, redirectBase, "err", err.Error())
		return
	}
	if err := os.MkdirAll(siteDir, 0755); err != nil {
		redirectWithQuery(w, r, redirectBase, "err", "Could not create site folder: "+err.Error())
		return
	}

	// Write starter HTML/CSS/JS if index.html does not already exist.
	if _, err := os.Stat(filepath.Join(siteDir, "index.html")); os.IsNotExist(err) {
		for fname, content := range starterSiteFiles(name, desc, tplKind) {
			if full, _, perr := safeSiteFilePath(siteDir, fname); perr == nil {
				_ = os.WriteFile(full, []byte(content), 0644)
			}
		}
	}

	m := &apps.AppManifest{
		Version:     1,
		ID:          id,
		Name:        name,
		Description: desc,
		Category:    "website",
		Image:       "nginx:alpine",
		Port:        80,
		Proxy:       proxyMode,
		MemoryMB:    64,
		Volumes:     []string{fmt.Sprintf("apps/sites/%s:/usr/share/nginx/html:ro", id)},
	}
	if err := apps.SaveCustomManifest(s.dataDir, m); err != nil {
		redirectWithQuery(w, r, redirectBase, "err", "Failed to save website manifest: "+err.Error())
		return
	}
	if s.db != nil {
		_, _ = s.db.Exec(`
			INSERT INTO app_states (id, name, category, image, status, proxy_mode, auto_start, created_at, updated_at)
			VALUES (?, ?, 'website', 'nginx:alpine', 'stopped', ?, 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET name = excluded.name, category = 'website', image = 'nginx:alpine', proxy_mode = excluded.proxy_mode, updated_at = CURRENT_TIMESTAMP
		`, m.ID, m.Name, m.Proxy)
	}
	http.Redirect(w, r, "/sites/"+urlQueryEscape(m.ID), http.StatusSeeOther)
}

func urlQueryEscape(s string) string {
	r := strings.NewReplacer(" ", "+", "&", "%26", "=", "%3D", "?", "%3F", "#", "%23")
	return r.Replace(s)
}

func (s *Server) handleAPISiteFiles(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	siteDir, err := s.siteDirForID(id)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	var files []siteFileEntry
	_ = filepath.WalkDir(siteDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, rerr := filepath.Rel(siteDir, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		var sz int64
		if info, ierr := d.Info(); ierr == nil {
			sz = info.Size()
		}
		files = append(files, siteFileEntry{
			Path:     rel,
			Size:     sz,
			SizeStr:  formatHumanBytes(sz),
			Editable: isEditableSiteFile(rel),
		})
		return nil
	})
	sort.Slice(files, func(i, j int) bool {
		if files[i].Path == "index.html" {
			return true
		}
		if files[j].Path == "index.html" {
			return false
		}
		return files[i].Path < files[j].Path
	})
	m, _ := apps.LoadCustomManifest(s.dataDir, id)
	var name, desc, proxyMode string
	if m != nil {
		name = m.Name
		desc = m.Description
		proxyMode = m.Proxy
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"id":          id,
		"name":        name,
		"description": desc,
		"proxy_mode":  proxyMode,
		"files":       files,
	})
}

func (s *Server) handleAPISiteFile(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		rel := strings.TrimSpace(r.URL.Query().Get("path"))
		siteDir, err := s.siteDirForID(id)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		full, cleanRel, err := safeSiteFilePath(siteDir, rel)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			writeJSONError(w, http.StatusNotFound, "file not found")
			return
		}
		if info.Size() > maxSiteEditorBytes {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "file too large for inline editor")
			return
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !utf8.Valid(raw) {
			writeJSONError(w, http.StatusUnsupportedMediaType, "binary file cannot be edited as text")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"path":    cleanRel,
			"content": string(raw),
			"size":    len(raw),
		})

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxSiteEditorBytes+64*1024)
		var body struct {
			ID      string `json:"id"`
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		siteDir, err := s.siteDirForID(strings.TrimSpace(body.ID))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		full, cleanRel, err := safeSiteFilePath(siteDir, body.Path)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if err := os.WriteFile(full, []byte(body.Content), 0644); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": cleanRel, "size": len(body.Content)})

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAPISiteUpload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid multipart upload")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	id := strings.TrimSpace(r.FormValue("id"))
	siteDir, err := s.siteDirForID(id)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.MkdirAll(siteDir, 0755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	subdir := strings.Trim(strings.ReplaceAll(strings.TrimSpace(r.FormValue("subdir")), "\\", "/"), "/")

	var saved []string
	for _, fh := range r.MultipartForm.File["files"] {
		if len(saved) >= maxSiteFileCount {
			break
		}
		baseName := filepath.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
		rel := baseName
		if subdir != "" {
			rel = subdir + "/" + baseName
		}
		full, cleanRel, perr := safeSiteFilePath(siteDir, rel)
		if perr != nil {
			continue
		}
		src, oerr := fh.Open()
		if oerr != nil {
			continue
		}
		_ = os.MkdirAll(filepath.Dir(full), 0755)
		dst, cerr := os.Create(full)
		if cerr != nil {
			_ = src.Close()
			continue
		}
		_, _ = io.Copy(dst, io.LimitReader(src, maxSiteUploadBytes))
		_ = dst.Close()
		_ = src.Close()
		saved = append(saved, cleanRel)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": saved})
}

func (s *Server) handleAPISiteDeleteFile(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	siteDir, err := s.siteDirForID(strings.TrimSpace(body.ID))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	full, cleanRel, err := safeSiteFilePath(siteDir, body.Path)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := os.Remove(full); err != nil {
		writeJSONError(w, http.StatusNotFound, "file not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": cleanRel})
}

func (s *Server) handleAPISiteRenameFile(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		ID   string `json:"id"`
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	siteDir, err := s.siteDirForID(body.ID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	fromFull, fromRel, err := safeSiteFilePath(siteDir, body.From)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "source: "+err.Error())
		return
	}
	toFull, toRel, err := safeSiteFilePath(siteDir, body.To)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "destination: "+err.Error())
		return
	}
	if fromRel == toRel {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "from": fromRel, "to": toRel})
		return
	}
	if _, err := os.Stat(fromFull); err != nil {
		writeJSONError(w, http.StatusNotFound, "source file not found")
		return
	}
	if _, err := os.Stat(toFull); err == nil {
		writeJSONError(w, http.StatusConflict, "destination file already exists")
		return
	}
	if err := os.MkdirAll(filepath.Dir(toFull), 0755); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(fromFull, toFull); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "from": fromRel, "to": toRel})
}

type siteEditorPageData struct {
	SiteID      string
	SiteName    string
	Description string
	Status      string
	ProxyMode   string
	HostPort    int
	OpenURL     string
	Theme       string
}

func (s *Server) handleSiteEditorPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/sites/"), "/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	m, err := s.loadAnyManifest(id)
	if err != nil || m == nil || m.Category != "website" {
		http.NotFound(w, r)
		return
	}
	status := "stopped"
	hostPort := m.HostPort
	if s.db != nil {
		var dbStatus string
		var dbPort int
		if qerr := s.db.QueryRow(`SELECT COALESCE(status, 'stopped'), COALESCE(port, 0) FROM app_states WHERE id = ?`, id).Scan(&dbStatus, &dbPort); qerr == nil {
			if dbStatus != "" {
				status = dbStatus
			}
			if dbPort > 0 {
				hostPort = dbPort
			}
		}
	}
	if s.docker != nil && s.docker.IsAvailable(r.Context()) {
		if c, ferr := s.docker.FindContainerByAppID(r.Context(), id); ferr == nil && c != nil && strings.EqualFold(c.State, "running") {
			status = "running"
		} else if status == "running" {
			status = "stopped"
		}
	}
	theme := "light"
	if s.db != nil {
		var t string
		if qerr := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'theme'`).Scan(&t); qerr == nil && strings.TrimSpace(t) != "" {
			theme = strings.TrimSpace(t)
		}
	}
	tmpl, ok := s.templates["site_editor.html"]
	if !ok {
		http.Error(w, "site editor template unavailable", http.StatusInternalServerError)
		return
	}
	data := siteEditorPageData{
		SiteID:      m.ID,
		SiteName:    m.Name,
		Description: m.Description,
		Status:      status,
		ProxyMode:   m.Proxy,
		HostPort:    hostPort,
		OpenURL:     resolveAppOpenURL(m, hostPort, status),
		Theme:       theme,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := tmpl.Execute(w, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleAPISiteSettings(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var body struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		ProxyMode   string `json:"proxy_mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	id := strings.TrimSpace(body.ID)
	m, err := apps.LoadCustomManifest(s.dataDir, id)
	if err != nil || m == nil || m.Category != "website" {
		writeJSONError(w, http.StatusNotFound, "website not found")
		return
	}
	if n := strings.TrimSpace(body.Name); n != "" {
		m.Name = n
	}
	m.Description = strings.TrimSpace(body.Description)
	if body.ProxyMode == "port" || body.ProxyMode == "path" {
		m.Proxy = body.ProxyMode
	}
	if err := apps.SaveCustomManifest(s.dataDir, m); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.db != nil {
		_, _ = s.db.Exec(`UPDATE app_states SET name = ?, proxy_mode = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, m.Name, m.Proxy, m.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": m.ID, "name": m.Name, "proxy_mode": m.Proxy})
}

func (s *Server) handleAPISiteDelete(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	if id == "" {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		id = strings.TrimSpace(body.ID)
	}
	siteDir, err := s.siteDirForID(id)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.docker != nil && s.docker.IsAvailable(r.Context()) {
		_ = s.docker.Remove(r.Context(), id, true)
	}
	if s.proxy != nil {
		s.proxy.Unregister(id)
	}
	_ = apps.DeleteCustomManifest(s.dataDir, id)
	_ = os.RemoveAll(siteDir)
	if s.db != nil {
		_, _ = s.db.Exec(`DELETE FROM app_states WHERE id = ?`, id)
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") || r.URL.Query().Get("ajax") == "1" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": id})
		return
	}
	redirectWithQuery(w, r, "/", "msg", "Deleted hosted website.")
}
