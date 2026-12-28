// media_library.go powers Admin/Host media uploads ("Add Media"), intact folder browsing
// in /library?dir=..., and built-in viewers for common file types at /view/media/...
//
// Files are stored inside <dataDir>/media/library/ preserving uploaded folder hierarchies.
// Streaming uses /media/<rel> (http.ServeFile with Range support) so connected devices and
// peer Ark instances can stream video/audio and download any file type cleanly.
package web

import (
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	mediaLibraryRootSubdir = "media/library"
	maxTextViewerBytes     = 2 << 20 // 2 MB preview cap keeps browser tabs responsive
)

// BreadcrumbItem represents one clickable segment when browsing a library folder.
type BreadcrumbItem struct {
	Label  string
	URL    string
	IsLast bool
}

// MediaViewerData holds view-model fields for templates/media_viewer.html.
type MediaViewerData struct {
	Title       string
	FileName    string
	RelPath     string
	ParentDir   string
	ParentURL   string
	ParentLabel string
	StreamURL   string
	Kind        string // "video", "audio", "image", "pdf", "text", "other"
	Category    string
	Ext         string
	Size        string
	Date        string
	TextContent string
	Truncated   bool
	IsAdmin     bool
}

// cleanMediaLibraryRel normalizes a user-supplied relative path under media/library/,
// allowing nested folder paths while rejecting traversal, hidden dotfiles, and Windows separators.
func cleanMediaLibraryRel(raw string) (string, bool) {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	normalized = strings.TrimLeft(normalized, "/")
	if normalized == "" {
		return "", false
	}
	parts := strings.Split(normalized, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." || p == ".." || strings.HasPrefix(p, ".") {
			return "", false
		}
		if strings.ContainsAny(p, "\x00\r\n") {
			return "", false
		}
		// Reject reserved Windows path characters other than safe spaces/punctuation.
		if strings.ContainsAny(p, `<>:"|?*`) {
			return "", false
		}
		cleanParts = append(cleanParts, p)
	}
	if len(cleanParts) == 0 {
		return "", false
	}
	out := path.Join(cleanParts...)
	if out == "." || strings.HasPrefix(out, "..") {
		return "", false
	}
	return out, true
}

func classifyMediaKind(fileName string) (kind string, category string) {
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".mp4", ".webm", ".mov", ".m4v", ".ogv", ".mkv":
		return "video", "Video"
	case ".mp3", ".m4a", ".aac", ".wav", ".ogg", ".opus", ".flac", ".weba":
		return "audio", "Music"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".bmp", ".avif", ".ico":
		return "image", "Image"
	case ".pdf":
		return "pdf", "Documents"
	case ".txt", ".md", ".markdown", ".csv", ".tsv", ".json", ".xml", ".yaml", ".yml",
		".log", ".ini", ".conf", ".cfg", ".sh", ".bat", ".ps1", ".py", ".js", ".ts",
		".go", ".css", ".html", ".htm", ".sql", ".c", ".h", ".cpp", ".rs", ".toml", ".epub":
		if ext == ".epub" {
			return "other", "Documents"
		}
		return "text", "Documents"
	case ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".odt", ".ods", ".odp", ".rtf", ".cbz", ".cbr":
		return "other", "Documents"
	default:
		return "other", "File"
	}
}

func buildMediaViewURL(mediaRel string) string {
	parts := strings.Split(strings.TrimPrefix(mediaRel, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/view/media/" + strings.Join(parts, "/")
}

func buildMediaRawURL(mediaRel string) string {
	parts := strings.Split(strings.TrimPrefix(mediaRel, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/media/" + strings.Join(parts, "/")
}

func dirSummaryStats(dirPath string) (count int, totalBytes int64) {
	_ = filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(strings.ToLower(d.Name()), ".part") {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			count++
			totalBytes += info.Size()
		}
		return nil
	})
	return count, totalBytes
}

// scanMediaLibraryDir returns folders and files directly inside <dataDir>/media/library/<subDir>.
func (s *Server) scanMediaLibraryDir(subDir, queryFilter, catFilter string) []LibraryItemView {
	if s.dataDir == "" {
		return nil
	}
	rootDir := filepath.Join(s.dataDir, filepath.FromSlash(mediaLibraryRootSubdir))
	targetDir := rootDir
	if subDir != "" {
		cleanSub, ok := cleanMediaLibraryRel(subDir)
		if !ok {
			return nil
		}
		targetDir = filepath.Join(rootDir, filepath.FromSlash(cleanSub))
		if !strings.HasPrefix(targetDir, rootDir+string(filepath.Separator)) {
			return nil
		}
		subDir = cleanSub
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return nil
	}

	q := strings.ToLower(strings.TrimSpace(queryFilter))
	cat := strings.ToLower(strings.TrimSpace(catFilter))
	var items []LibraryItemView

	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(strings.ToLower(name), ".part") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		relUnderLib := name
		if subDir != "" {
			relUnderLib = path.Join(subDir, name)
		}
		relPath := path.Join(mediaLibraryRootSubdir, relUnderLib)

		if e.IsDir() {
			if cat != "" && cat != "all" && !strings.EqualFold(cat, "folder") {
				continue
			}
			count, totalSize := dirSummaryStats(filepath.Join(targetDir, name))
			desc := fmt.Sprintf("%d item%s", count, pluralS(count))
			if q != "" && !strings.Contains(strings.ToLower(name+" folder "+desc), q) {
				continue
			}
			items = append(items, LibraryItemView{
				Title:       name,
				FileName:    name,
				RelPath:     relPath,
				Category:    "Folder",
				Description: desc,
				Size:        formatHumanBytes(totalSize),
				Date:        info.ModTime().Format("2006-01-02"),
				OpenURL:     "/library?dir=" + url.QueryEscape(relUnderLib),
				IconURL:     "/api/library/icon?file=" + url.QueryEscape(name) + "&cat=Folder",
				IsFolder:    true,
				ItemCount:   count,
			})
			continue
		}

		kind, category := classifyMediaKind(name)
		if cat != "" && cat != "all" && !strings.EqualFold(category, catFilter) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(name+" "+category), q) {
			continue
		}
		mediaRel := strings.TrimPrefix(relPath, "media/")
		previewKind, previewURL := "", ""
		if kind == "image" || kind == "video" || kind == "text" {
			previewKind = kind
			previewURL = buildMediaRawURL(mediaRel)
		}
		items = append(items, LibraryItemView{
			Title:       name,
			FileName:    name,
			RelPath:     relPath,
			Category:    category,
			Size:        formatHumanBytes(info.Size()),
			Date:        info.ModTime().Format("2006-01-02"),
			OpenURL:     buildMediaViewURL(mediaRel),
			IconURL:     "/api/library/icon?file=" + url.QueryEscape(name) + "&cat=" + url.QueryEscape(category),
			PreviewKind: previewKind,
			PreviewURL:  previewURL,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsFolder != items[j].IsFolder {
			return items[i].IsFolder
		}
		return strings.ToLower(items[i].Title) < strings.ToLower(items[j].Title)
	})
	return items
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// walkAllAddedMediaFiles returns every nested file under media/library/ for peer catalogs and search.
func (s *Server) walkAllAddedMediaFiles() []LibraryItemView {
	if s.dataDir == "" {
		return nil
	}
	rootDir := filepath.Join(s.dataDir, filepath.FromSlash(mediaLibraryRootSubdir))
	var out []LibraryItemView
	_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(strings.ToLower(name), ".part") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		relUnderRoot, err := filepath.Rel(rootDir, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relUnderRoot)
		relPath := path.Join(mediaLibraryRootSubdir, relSlash)
		kind, category := classifyMediaKind(name)
		mediaRel := strings.TrimPrefix(relPath, "media/")
		previewKind, previewURL := "", ""
		if kind == "image" || kind == "video" || kind == "text" {
			previewKind = kind
			previewURL = buildMediaRawURL(mediaRel)
		}
		out = append(out, LibraryItemView{
			Title:       name,
			FileName:    name,
			RelPath:     relPath,
			Category:    category,
			Size:        formatHumanBytes(info.Size()),
			Date:        info.ModTime().Format("2006-01-02"),
			OpenURL:     buildMediaViewURL(mediaRel),
			IconURL:     "/api/library/icon?file=" + url.QueryEscape(name) + "&cat=" + url.QueryEscape(category),
			PreviewKind: previewKind,
			PreviewURL:  previewURL,
		})
		return nil
	})
	return out
}

func buildLibraryBreadcrumbs(dir string) []BreadcrumbItem {
	crumbs := []BreadcrumbItem{{Label: "Library", URL: "/library", IsLast: dir == ""}}
	if dir == "" {
		return crumbs
	}
	parts := strings.Split(dir, "/")
	acc := ""
	for i, p := range parts {
		if acc == "" {
			acc = p
		} else {
			acc = acc + "/" + p
		}
		crumbs = append(crumbs, BreadcrumbItem{
			Label:  p,
			URL:    "/library?dir=" + url.QueryEscape(acc),
			IsLast: i == len(parts)-1,
		})
	}
	return crumbs
}

// handleAPILibraryUpload saves one uploaded file (preserving folder path via rel_path) into data/media/library/.
// Accessible to both the Host and remote Admin clients. Any file type is accepted.
func (s *Server) handleAPILibraryUpload(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if !s.isAdminRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "Admin or host access required"})
		return
	}
	if s.dataDir == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Data directory not configured"})
		return
	}

	// Stream multipart payloads above 32 MB to temporary disk files instead of buffering in RAM.
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid upload request: " + err.Error()})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	srcFile, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Missing file field"})
		return
	}
	defer srcFile.Close()

	rawRel := strings.TrimSpace(r.FormValue("rel_path"))
	if rawRel == "" {
		rawRel = header.Filename
	}
	if targetDir := strings.TrimSpace(r.FormValue("target_dir")); targetDir != "" {
		cleanDir, ok := cleanMediaLibraryRel(targetDir)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid target folder path"})
			return
		}
		rawRel = cleanDir + "/" + rawRel
	}

	cleanRel, ok := cleanMediaLibraryRel(rawRel)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid file or folder path"})
		return
	}

	rootDir := filepath.Join(s.dataDir, filepath.FromSlash(mediaLibraryRootSubdir))
	absRoot, _ := filepath.Abs(rootDir)
	destPath := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(cleanRel)))
	if !strings.HasPrefix(destPath, absRoot+string(filepath.Separator)) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Path escapes library directory"})
		return
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Failed to create folder"})
		return
	}

	tmpPath := destPath + ".part"
	dst, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Failed to write file"})
		return
	}
	written, copyErr := io.Copy(dst, srcFile)
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Upload failed while writing file"})
		return
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Failed to finalize uploaded file"})
		return
	}

	fullRel := path.Join(mediaLibraryRootSubdir, cleanRel)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"rel_path": fullRel,
		"bytes":    written,
		"view_url": buildMediaViewURL(strings.TrimPrefix(fullRel, "media/")),
	})
}

// handleMediaViewer renders a built-in viewer page at /view/media/<rel> for common file types,
// with a Download link and streaming URL (/media/<rel>) for every file type.
func (s *Server) handleMediaViewer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.dataDir == "" {
		http.NotFound(w, r)
		return
	}
	rawRel := strings.TrimPrefix(r.URL.Path, "/view/media/")
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rawRel, "\\", "/")), "/")
	if cleaned == "" || strings.HasPrefix(cleaned, ".") {
		http.NotFound(w, r)
		return
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			http.NotFound(w, r)
			return
		}
	}

	baseDir := filepath.Join(s.dataDir, "media")
	absBase, _ := filepath.Abs(baseDir)
	fullPath := filepath.Clean(filepath.Join(absBase, filepath.FromSlash(cleaned)))
	if !strings.HasPrefix(fullPath, absBase+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	info, err := os.Stat(fullPath)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	name := filepath.Base(fullPath)
	kind, category := classifyMediaKind(name)
	ext := strings.ToLower(filepath.Ext(name))

	parentURL := "/library"
	parentLabel := "Library"
	parentDir := ""
	if strings.HasPrefix(cleaned, "library/") {
		underLib := strings.TrimPrefix(cleaned, "library/")
		if idx := strings.LastIndex(underLib, "/"); idx > 0 {
			parentDir = underLib[:idx]
			parentURL = "/library?dir=" + url.QueryEscape(parentDir)
			parentLabel = path.Base(parentDir)
		}
	}

	var textContent string
	truncated := false
	if kind == "text" {
		if f, oerr := os.Open(fullPath); oerr == nil {
			buf, _ := io.ReadAll(io.LimitReader(f, maxTextViewerBytes+1))
			_ = f.Close()
			if len(buf) > maxTextViewerBytes {
				buf = buf[:maxTextViewerBytes]
				truncated = true
			}
			textContent = string(buf)
		}
	}

	viewData := &MediaViewerData{
		Title:       name,
		FileName:    name,
		RelPath:     "media/" + cleaned,
		ParentDir:   parentDir,
		ParentURL:   parentURL,
		ParentLabel: parentLabel,
		StreamURL:   buildMediaRawURL(cleaned),
		Kind:        kind,
		Category:    category,
		Ext:         strings.TrimPrefix(ext, "."),
		Size:        formatHumanBytes(info.Size()),
		Date:        info.ModTime().Format("2006-01-02"),
		TextContent: textContent,
		Truncated:   truncated,
		IsAdmin:     s.isAdminRequest(r),
	}

	data := PageData{
		Title:       name,
		ActiveNav:   "library",
		IsAdmin:     s.isAdminRequest(r),
		MediaViewer: viewData,
	}
	s.render(w, r, "media_viewer.html", data)
}
