// media_library.go powers Admin/Host media uploads ("Add Media"), intact folder browsing
// in /library?dir=..., and built-in viewers for common file types at /view/media/...
//
// Files are stored inside <dataDir>/media/library/ preserving uploaded folder hierarchies.
// Streaming uses /media/<rel> (http.ServeFile with Range support) so connected devices and
// peer Ark instances can stream video/audio and download any file type cleanly.
package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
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
	ParentLabel  string
	StreamURL       string
	ProbeURL        string
	PrepareURL      string
	TranscodeURL    string
	TranscodeAltURL string
	Kind            string // "video", "audio", "image", "pdf", "text", "iframe", "other"
	Category     string
	Ext          string
	Size         string
	Date         string
	TextContent  string
	Truncated    bool
	IsAdmin      bool
	PeerName     string
	HideDownload bool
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

func encodeMediaRel(mediaRel string) string {
	parts := strings.Split(strings.TrimPrefix(mediaRel, "/"), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func buildMediaViewURL(mediaRel string) string {
	return "/view/media/" + encodeMediaRel(mediaRel)
}

func buildMediaRawURL(mediaRel string) string {
	return "/media/" + encodeMediaRel(mediaRel)
}

func buildMediaTranscodeURL(mediaRel string) string {
	return "/api/media/stream/" + encodeMediaRel(mediaRel)
}

func resolveMediaFile(dataDir, rawRel string) (cleaned, fullPath string, info os.FileInfo, ok bool) {
	if dataDir == "" {
		return "", "", nil, false
	}
	cleaned = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rawRel, "\\", "/")), "/")
	if cleaned == "" || strings.HasPrefix(cleaned, ".") {
		return "", "", nil, false
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", "", nil, false
		}
	}
	baseDir := filepath.Join(dataDir, "media")
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", "", nil, false
	}
	fullPath = filepath.Clean(filepath.Join(absBase, filepath.FromSlash(cleaned)))
	if !strings.HasPrefix(fullPath, absBase+string(filepath.Separator)) {
		return "", "", nil, false
	}
	info, err = os.Stat(fullPath)
	if err != nil || info.IsDir() {
		return "", "", nil, false
	}
	return cleaned, fullPath, info, true
}

func isHiddenTempName(name string) bool {
	return strings.HasPrefix(name, ".")
}

func dirSummaryStats(dirPath string) (count int, totalBytes int64) {
	_ = filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if isHiddenTempName(d.Name()) {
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
		if isHiddenTempName(name) {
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
		if isHiddenTempName(name) {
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

	// Cap single upload payload at 10 GB while streaming multipart chunks above 32 MB to disk.
	r.Body = http.MaxBytesReader(w, r.Body, 10<<30)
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

	dst, err := os.CreateTemp(filepath.Dir(destPath), ".ark-upload-*.part")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "Failed to write file"})
		return
	}
	tmpPath := dst.Name()
	_ = os.Chmod(tmpPath, 0o644)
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

type ffmpegInfo struct {
	ffmpegPath  string
	ffprobePath string
	major       int
	hwEncoder   string // "h264_nvenc", "h264_qsv", "h264_amf", "h264_videotoolbox", or ""
}

var (
	ffmpegOnce      sync.Once
	cachedFFmpeg    ffmpegInfo
	mediaStreamSem  = make(chan struct{}, 4)
	mediaProbeCache sync.Map // target -> cachedProbe
)

type cachedProbe struct {
	Codec    string  `json:"codec"`
	PixFmt   string  `json:"pix_fmt"`
	Duration float64 `json:"duration"`
}

func detectHardwareH264Encoder(ffmpegPath string, major int) string {
	if ffmpegPath == "" || major < 4 {
		return ""
	}
	for _, enc := range []string{"h264_nvenc", "h264_qsv", "h264_amf", "h264_videotoolbox"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := exec.CommandContext(ctx, ffmpegPath,
			"-v", "error",
			"-f", "lavfi", "-i", "color=c=black:s=256x144:d=0.1",
			"-frames:v", "1",
			"-c:v", enc,
			"-f", "null", "-",
		).Run()
		cancel()
		if err == nil {
			log.Printf("[Ark] Detected hardware H.264 encoder: %s", enc)
			return enc
		}
	}
	return ""
}

func buildVideoEncodeArgs(ff ffmpegInfo, codec, pixFmt string) []string {
	if codec == "h264" && (pixFmt == "yuv420p" || pixFmt == "") {
		return []string{"-c:v", "copy"}
	}
	switch ff.hwEncoder {
	case "h264_nvenc":
		return []string{"-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ll", "-g", "48", "-pix_fmt", "yuv420p"}
	case "h264_qsv":
		return []string{"-c:v", "h264_qsv", "-preset", "veryfast", "-g", "48", "-pix_fmt", "nv12"}
	case "h264_amf":
		return []string{"-c:v", "h264_amf", "-quality", "speed", "-usage", "lowlatency", "-g", "48", "-pix_fmt", "yuv420p"}
	case "h264_videotoolbox":
		return []string{"-c:v", "h264_videotoolbox", "-realtime", "true", "-g", "48", "-pix_fmt", "yuv420p"}
	default:
		return []string{"-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-crf", "23", "-pix_fmt", "yuv420p"}
	}
}

func parseFFmpegMajorVersion(out string) int {
	// Matches lines like "ffmpeg version 8.1.2-..." or "ffmpeg version n6.1.1-...".
	fields := strings.Fields(out)
	if len(fields) < 3 {
		return 0
	}
	ver := strings.TrimPrefix(strings.ToLower(fields[2]), "n")
	dot := strings.IndexByte(ver, '.')
	if dot <= 0 {
		return 0
	}
	n, err := strconv.Atoi(ver[:dot])
	if err != nil {
		return 0
	}
	return n
}

func resolveBestFFmpeg() ffmpegInfo {
	ffmpegOnce.Do(func() {
		binName := "ffmpeg"
		probeName := "ffprobe"
		if runtime.GOOS == "windows" {
			binName = "ffmpeg.exe"
			probeName = "ffprobe.exe"
		}
		var best ffmpegInfo
		seen := map[string]bool{}
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if dir == "" {
				continue
			}
			cand := filepath.Join(dir, binName)
			low := strings.ToLower(filepath.Clean(cand))
			if seen[low] {
				continue
			}
			seen[low] = true
			st, err := os.Stat(cand)
			if err != nil || st.IsDir() {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			out, verr := exec.CommandContext(ctx, cand, "-version").Output()
			cancel()
			if verr != nil {
				continue
			}
			major := parseFFmpegMajorVersion(string(out))
			if best.ffmpegPath == "" || major > best.major {
				probe := filepath.Join(dir, probeName)
				if pst, perr := os.Stat(probe); perr != nil || pst.IsDir() {
					probe, _ = exec.LookPath("ffprobe")
				}
				best = ffmpegInfo{ffmpegPath: cand, ffprobePath: probe, major: major}
			}
		}
		if best.ffmpegPath == "" {
			if p, err := exec.LookPath("ffmpeg"); err == nil {
				probe, _ := exec.LookPath("ffprobe")
				best = ffmpegInfo{ffmpegPath: p, ffprobePath: probe}
			}
		}
		best.hwEncoder = detectHardwareH264Encoder(best.ffmpegPath, best.major)
		cachedFFmpeg = best
	})
	return cachedFFmpeg
}

func cachedProbeVideoInfo(ctx context.Context, ff ffmpegInfo, target string) cachedProbe {
	if v, ok := mediaProbeCache.Load(target); ok {
		return v.(cachedProbe)
	}
	codec, pixFmt, dur := probeVideoInfo(ctx, ff, target)
	cp := cachedProbe{Codec: codec, PixFmt: pixFmt, Duration: dur}
	if dur > 0 || codec != "" {
		mediaProbeCache.Store(target, cp)
	}
	return cp
}

// handleMediaProbe returns fast ffprobe metadata (duration, codec, pix_fmt) so the viewer can
// render a full-length scrubber immediately while instant-start streaming begins.
func (s *Server) handleMediaProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	ff := resolveBestFFmpeg()
	if ff.ffprobePath == "" {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"ok": false, "error": "ffprobe not available"})
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	var target string
	if kind == "peer" {
		peerID := strings.TrimSpace(r.URL.Query().Get("peer"))
		rec, ok := s.resolvePeerRecordByID(peerID)
		if !ok {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "Peer unreachable"})
			return
		}
		cleanRel := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rawPath, "\\", "/")), "/")
		if cleanRel == "" || strings.HasPrefix(cleanRel, ".") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid path"})
			return
		}
		for _, seg := range strings.Split(cleanRel, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid path"})
				return
			}
		}
		target = strings.TrimRight(rec.BaseURL, "/") + "/media/" + encodeMediaRel(cleanRel)
	} else {
		_, fullPath, _, ok := resolveMediaFile(s.dataDir, rawPath)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "File not found"})
			return
		}
		target = fullPath
	}
	cp := cachedProbeVideoInfo(r.Context(), ff, target)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"codec":    cp.Codec,
		"pix_fmt":  cp.PixFmt,
		"duration": cp.Duration,
		"hw":       ff.hwEncoder,
	})
}

// streamFFmpegToHTTP live-remuxes or transcodes a local file or verified peer HTTP URL
// to fragmented MP4 with optional instant ?ss=<sec> keyframe seeking and GPU acceleration.
func streamFFmpegToHTTP(w http.ResponseWriter, r *http.Request, inputTarget string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	ff := resolveBestFFmpeg()
	if ff.ffmpegPath == "" {
		http.Error(w, "ffmpeg not available", http.StatusNotImplemented)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	// Briefly wait for an aborted previous seek stream to release its semaphore slot.
	waitTimer := time.NewTimer(350 * time.Millisecond)
	select {
	case mediaStreamSem <- struct{}{}:
		waitTimer.Stop()
		defer func() { <-mediaStreamSem }()
	case <-waitTimer.C:
		http.Error(w, "Video stream busy; try again shortly", http.StatusServiceUnavailable)
		return
	case <-r.Context().Done():
		waitTimer.Stop()
		return
	}

	cp := cachedProbeVideoInfo(r.Context(), ff, inputTarget)
	videoArgs := buildVideoEncodeArgs(ff, cp.Codec, cp.PixFmt)

	var seekSec float64
	if rawSS := strings.TrimSpace(r.URL.Query().Get("ss")); rawSS != "" {
		if parsed, err := strconv.ParseFloat(rawSS, 64); err == nil && parsed > 0 {
			seekSec = parsed
		}
	}

	movFlags := "frag_keyframe+empty_moov"
	if ff.major >= 4 {
		movFlags = "frag_keyframe+empty_moov+default_base_moof"
	}
	args := []string{
		"-loglevel", "error",
		"-probesize", "1M", "-analyzeduration", "1M",
		"-fflags", "+genpts+discardcorrupt",
	}
	// Place -ss BEFORE -i for instant keyframe seeking without decoding earlier frames.
	if seekSec > 0 {
		args = append(args, "-ss", strconv.FormatFloat(seekSec, 'f', 2, 64))
	}
	args = append(args,
		"-i", inputTarget,
		"-map", "0:v:0", "-map", "0:a:0?",
	)
	args = append(args, videoArgs...)
	args = append(args, "-c:a", "aac")
	if ff.major < 4 {
		args = append(args, "-strict", "-2")
	}
	args = append(args,
		"-ac", "2", "-b:a", "128k",
		"-avoid_negative_ts", "make_zero",
		"-frag_duration", "500000",
		"-flush_packets", "1",
		"-movflags", movFlags,
		"-f", "mp4", "pipe:1",
	)

	cmd := exec.CommandContext(r.Context(), ff.ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "Stream setup failed", http.StatusInternalServerError)
		return
	}
	if err := cmd.Start(); err != nil {
		http.Error(w, "Failed to start stream", http.StatusInternalServerError)
		return
	}

	// Read a small initial chunk before writing headers so fast ffmpeg errors return 502 instead of empty 200.
	firstBuf := make([]byte, 4096)
	n, firstErr := stdout.Read(firstBuf)
	if n == 0 {
		waitErr := cmd.Wait()
		if r.Context().Err() == nil {
			log.Printf("[Ark] ffmpeg stream produced no output for %s: readErr=%v waitErr=%v (%s)", inputTarget, firstErr, waitErr, strings.TrimSpace(stderr.String()))
			http.Error(w, "Failed to transcode video stream", http.StatusBadGateway)
		}
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	flusher, canFlush := w.(http.Flusher)
	_, _ = w.Write(firstBuf[:n])
	if canFlush {
		flusher.Flush()
	}
	if firstErr == nil {
		buf := make([]byte, 32*1024)
		for {
			rn, rerr := stdout.Read(buf)
			if rn > 0 {
				if _, werr := w.Write(buf[:rn]); werr != nil {
					break
				}
				if canFlush {
					flusher.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
	}
	if err := cmd.Wait(); err != nil && r.Context().Err() == nil {
		log.Printf("[Ark] ffmpeg stream ended with error for %s: %v (%s)", inputTarget, err, strings.TrimSpace(stderr.String()))
	}
}

func (s *Server) handleMediaStream(w http.ResponseWriter, r *http.Request) {
	_, fullPath, _, ok := resolveMediaFile(s.dataDir, strings.TrimPrefix(r.URL.Path, "/api/media/stream/"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	streamFFmpegToHTTP(w, r, fullPath)
}

// handlePeerMediaStream runs ffmpeg locally against a discovered peer's raw /media/ URL,
// so peer MKVs play even when the peer lacks ffmpeg or runs an older Ark build.
func (s *Server) handlePeerMediaStream(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/media/peer-stream/")
	peerID, rest, hasSlash := strings.Cut(trimmed, "/")
	if peerID == "" || !hasSlash || rest == "" {
		http.NotFound(w, r)
		return
	}
	if decoded, err := url.PathUnescape(peerID); err == nil && decoded != "" {
		peerID = decoded
	}
	rec, ok := s.resolvePeerRecordByID(peerID)
	if !ok {
		http.Error(w, "Peer Ark instance is not currently reachable.", http.StatusBadGateway)
		return
	}
	cleanRel := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rest, "\\", "/")), "/")
	if cleanRel == "" || strings.HasPrefix(cleanRel, ".") {
		http.NotFound(w, r)
		return
	}
	for _, seg := range strings.Split(cleanRel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			http.NotFound(w, r)
			return
		}
	}
	peerRawURL := strings.TrimRight(rec.BaseURL, "/") + "/media/" + encodeMediaRel(cleanRel)
	streamFFmpegToHTTP(w, r, peerRawURL)
}

type mkvCacheJob struct {
	mu          sync.Mutex
	State       string  // "working", "ready", "error"
	Progress    float64 // 0..100
	DurationSec float64
	Error       string
	CachePath   string
	Key         string
}

var mkvCacheJobs sync.Map // key -> *mkvCacheJob

func mkvCacheKey(sourceKey string) string {
	sum := sha256.Sum256([]byte(sourceKey))
	return hex.EncodeToString(sum[:12])
}

func isValidCacheKey(key string) bool {
	if len(key) != 24 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func probeVideoInfo(ctx context.Context, ff ffmpegInfo, target string) (codec, pixFmt string, durationSec float64) {
	if ff.ffprobePath == "" {
		return "", "", 0
	}
	pCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pCtx, ff.ffprobePath,
		"-v", "error",
		"-probesize", "10M", "-analyzeduration", "10M",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,pix_fmt:format=duration",
		"-of", "default=noprint_wrappers=1",
		target,
	).Output()
	if err != nil {
		return "", "", 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "codec_name":
			codec = strings.ToLower(strings.TrimSpace(v))
		case "pix_fmt":
			pixFmt = strings.ToLower(strings.TrimSpace(v))
		case "duration":
			if d, perr := strconv.ParseFloat(strings.TrimSpace(v), 64); perr == nil && d > 0 {
				durationSec = d
			}
		}
	}
	return codec, pixFmt, durationSec
}

func parseFFmpegOutTimeSec(val string) float64 {
	// Format: HH:MM:SS.xxxxxx
	parts := strings.Split(strings.TrimSpace(val), ":")
	if len(parts) != 3 {
		return 0
	}
	h, err1 := strconv.ParseFloat(parts[0], 64)
	m, err2 := strconv.ParseFloat(parts[1], 64)
	s, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0
	}
	return h*3600 + m*60 + s
}

func (s *Server) startMKVCacheJob(key, inputTarget, cachePath string) *mkvCacheJob {
	if existing, ok := mkvCacheJobs.Load(key); ok {
		return existing.(*mkvCacheJob)
	}
	job := &mkvCacheJob{State: "working", Key: key, CachePath: cachePath}
	actual, loaded := mkvCacheJobs.LoadOrStore(key, job)
	if loaded {
		return actual.(*mkvCacheJob)
	}

	go func() {
		ff := resolveBestFFmpeg()
		if ff.ffmpegPath == "" {
			job.mu.Lock()
			job.State = "error"
			job.Error = "ffmpeg not available"
			job.mu.Unlock()
			return
		}
		mediaStreamSem <- struct{}{}
		defer func() { <-mediaStreamSem }()

		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			job.mu.Lock()
			job.State = "error"
			job.Error = "Failed to create cache directory"
			job.mu.Unlock()
			return
		}

		ctx := context.Background()
		codec, pixFmt, dur := probeVideoInfo(ctx, ff, inputTarget)
		job.mu.Lock()
		job.DurationSec = dur
		job.mu.Unlock()

		videoArgs := []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "23", "-pix_fmt", "yuv420p"}
		if codec == "h264" && (pixFmt == "yuv420p" || pixFmt == "") {
			videoArgs = []string{"-c:v", "copy"}
		}

		tmpPath := cachePath + ".tmp"
		_ = os.Remove(tmpPath)
		args := []string{
			"-y", "-loglevel", "error",
			"-probesize", "10M", "-analyzeduration", "10M",
			"-fflags", "+genpts",
			"-i", inputTarget,
			"-map", "0:v:0", "-map", "0:a:0?",
		}
		args = append(args, videoArgs...)
		args = append(args, "-c:a", "aac")
		if ff.major < 4 {
			args = append(args, "-strict", "-2")
		}
		args = append(args,
			"-ac", "2", "-b:a", "128k",
			"-movflags", "+faststart",
			"-progress", "pipe:1",
		)
		if ff.major >= 4 {
			args = append(args, "-nostats")
		}
		args = append(args, "-f", "mp4", tmpPath)

		cmd := exec.CommandContext(ctx, ff.ffmpegPath, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			job.mu.Lock()
			job.State = "error"
			job.Error = "Failed to start ffmpeg"
			job.mu.Unlock()
			return
		}
		if err := cmd.Start(); err != nil {
			job.mu.Lock()
			job.State = "error"
			job.Error = "Failed to launch ffmpeg"
			job.mu.Unlock()
			return
		}

		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			k, v, ok := strings.Cut(sc.Text(), "=")
			if !ok || dur <= 0 {
				continue
			}
			if k == "out_time" {
				sec := parseFFmpegOutTimeSec(v)
				pct := (sec / dur) * 100
				if pct > 99 {
					pct = 99
				}
				if pct > 0 {
					job.mu.Lock()
					if pct > job.Progress {
						job.Progress = pct
					}
					job.mu.Unlock()
				}
			}
		}

		if err := cmd.Wait(); err != nil {
			_ = os.Remove(tmpPath)
			log.Printf("[Ark] MKV faststart transcode failed for %s: %v (%s)", inputTarget, err, strings.TrimSpace(stderr.String()))
			job.mu.Lock()
			job.State = "error"
			job.Error = "Transcode failed"
			job.mu.Unlock()
			return
		}
		if err := os.Rename(tmpPath, cachePath); err != nil {
			_ = os.Remove(tmpPath)
			job.mu.Lock()
			job.State = "error"
			job.Error = "Failed to finalize cached MP4"
			job.mu.Unlock()
			return
		}
		job.mu.Lock()
		job.State = "ready"
		job.Progress = 100
		job.mu.Unlock()
	}()
	return job
}

// handleMediaPrepare starts or polls a cached faststart MP4 transcode so MKV videos play with
// full duration and instant HTTP Range scrubbing from the start.
func (s *Server) handleMediaPrepare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if resolveBestFFmpeg().ffmpegPath == "" {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"ok": false, "state": "error", "error": "ffmpeg not available"})
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	var sourceKey, inputTarget string

	switch kind {
	case "peer":
		peerID := strings.TrimSpace(r.URL.Query().Get("peer"))
		rec, ok := s.resolvePeerRecordByID(peerID)
		if !ok {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "state": "error", "error": "Peer unreachable"})
			return
		}
		cleanRel := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rawPath, "\\", "/")), "/")
		if cleanRel == "" || strings.HasPrefix(cleanRel, ".") {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "state": "error", "error": "Invalid path"})
			return
		}
		for _, seg := range strings.Split(cleanRel, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
				writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "state": "error", "error": "Invalid path"})
				return
			}
		}
		sourceKey = "peer:" + peerID + ":" + cleanRel
		inputTarget = strings.TrimRight(rec.BaseURL, "/") + "/media/" + encodeMediaRel(cleanRel)
	default:
		cleaned, fullPath, info, ok := resolveMediaFile(s.dataDir, rawPath)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "state": "error", "error": "File not found"})
			return
		}
		sourceKey = fmt.Sprintf("local:%s:%d:%d", cleaned, info.Size(), info.ModTime().Unix())
		inputTarget = fullPath
	}

	key := mkvCacheKey(sourceKey)
	cachePath := filepath.Join(s.dataDir, "media", ".cache", "mkv-"+key+".mp4")
	cacheURL := "/api/media/cache/" + key + ".mp4"
	if st, err := os.Stat(cachePath); err == nil && st.Size() > 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": "ready", "progress": 100, "url": cacheURL})
		return
	}
	job := s.startMKVCacheJob(key, inputTarget, cachePath)
	job.mu.Lock()
	state, prog, errMsg := job.State, job.Progress, job.Error
	job.mu.Unlock()
	if state == "error" {
		mkvCacheJobs.Delete(key)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "state": "error", "error": errMsg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": state, "progress": int(prog + 0.5), "url": cacheURL})
}

func (s *Server) handleMediaCacheServe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/media/cache/")
	key, ok := strings.CutSuffix(name, ".mp4")
	if !ok || !isValidCacheKey(key) {
		http.NotFound(w, r)
		return
	}
	cachePath := filepath.Join(s.dataDir, "media", ".cache", "mkv-"+key+".mp4")
	if st, err := os.Stat(cachePath); err != nil || st.IsDir() || st.Size() == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "video/mp4")
	http.ServeFile(w, r, cachePath)
}

// handleMediaViewer renders a built-in viewer page at /view/media/<rel> for common file types,
// with a Download link and streaming URL (/media/<rel>) for every file type.
func (s *Server) handleMediaViewer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	cleaned, fullPath, info, ok := resolveMediaFile(s.dataDir, strings.TrimPrefix(r.URL.Path, "/view/media/"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	name := filepath.Base(fullPath)
	kind, category := classifyMediaKind(name)
	ext := strings.ToLower(filepath.Ext(name))
	probeURL := ""
	transcodeURL := ""
	if ext == ".mkv" {
		if ff := resolveBestFFmpeg(); ff.ffmpegPath != "" {
			probeURL = "/api/media/probe?kind=local&path=" + url.QueryEscape(cleaned)
			transcodeURL = buildMediaTranscodeURL(cleaned)
			go func(info ffmpegInfo, target string) {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				cachedProbeVideoInfo(ctx, info, target)
			}(ff, fullPath)
		}
	}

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
		ParentLabel:  parentLabel,
		StreamURL:       buildMediaRawURL(cleaned),
		ProbeURL:        probeURL,
		TranscodeURL:    transcodeURL,
		Kind:            kind,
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
