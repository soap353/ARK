package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func uploadTestMedia(t *testing.T, mux http.Handler, remoteAddr, relPath, content string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("rel_path", relPath); err != nil {
		t.Fatalf("write rel_path: %v", err)
	}
	fw, err := mw.CreateFormFile("file", "upload.bin")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := io.WriteString(fw, content); err != nil {
		t.Fatalf("write file body: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/library/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.RemoteAddr = remoteAddr
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestAddMediaFoldersViewersAndPeerStreaming(t *testing.T) {
	srv, mux, _ := newContentStressServer(t)

	// Non-admin remote client cannot see Add Media or upload.
	reqRemLib := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqRemLib.RemoteAddr = "192.168.1.40:1111"
	wRemLib := httptest.NewRecorder()
	mux.ServeHTTP(wRemLib, reqRemLib)
	if wRemLib.Code != http.StatusOK {
		t.Fatalf("remote GET /library returned %d", wRemLib.Code)
	}
	if strings.Contains(wRemLib.Body.String(), `id="lib-add-media-btn"`) {
		t.Errorf("non-admin remote client should not see Add Media button")
	}
	wDenied := uploadTestMedia(t, mux, "192.168.1.40:1111", "FieldManuals/notes.txt", "hello")
	if wDenied.Code != http.StatusForbidden {
		t.Fatalf("expected non-admin upload 403, got %d", wDenied.Code)
	}

	// Grant admin status to 192.168.1.50 and verify upload works with intact folder structure.
	if _, err := srv.db.Exec(`INSERT INTO lan_clients (ip, is_admin, first_seen, last_seen) VALUES ('192.168.1.50', 1, 'now', 'now')`); err != nil {
		t.Fatalf("insert admin client: %v", err)
	}
	reqAdminLib := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqAdminLib.RemoteAddr = "192.168.1.50:2222"
	wAdminLib := httptest.NewRecorder()
	mux.ServeHTTP(wAdminLib, reqAdminLib)
	if !strings.Contains(wAdminLib.Body.String(), "Add Media") {
		t.Errorf("admin remote client should see Add Media button")
	}

	// Traversal must be rejected.
	wBad := uploadTestMedia(t, mux, "192.168.1.50:2222", "../../escape.txt", "nope")
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("expected traversal upload 400, got %d", wBad.Code)
	}

	// Upload mixed file types inside a folder.
	if w := uploadTestMedia(t, mux, "192.168.1.50:2222", "FieldManuals/notes.txt", "Water boiling: 1 minute."); w.Code != http.StatusOK {
		t.Fatalf("upload notes.txt failed: %d %s", w.Code, w.Body.String())
	}
	if w := uploadTestMedia(t, mux, "127.0.0.1:54321", "FieldManuals/clip.mp4", "FAKE_MP4_PAYLOAD"); w.Code != http.StatusOK {
		t.Fatalf("upload clip.mp4 failed: %d %s", w.Code, w.Body.String())
	}
	if w := uploadTestMedia(t, mux, "127.0.0.1:54321", "FieldManuals/archive.xyz", "RAW_BINARY"); w.Code != http.StatusOK {
		t.Fatalf("upload archive.xyz failed: %d %s", w.Code, w.Body.String())
	}

	// Root /library displays FieldManuals as a folder tile.
	reqRoot := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqRoot.RemoteAddr = "192.168.1.40:1111"
	wRoot := httptest.NewRecorder()
	mux.ServeHTTP(wRoot, reqRoot)
	if !strings.Contains(wRoot.Body.String(), "FieldManuals") || !strings.Contains(wRoot.Body.String(), `/library?dir=FieldManuals`) {
		t.Fatalf("expected FieldManuals folder tile on /library")
	}

	// Clicking into the folder shows its items in the grid with breadcrumb.
	reqDir := httptest.NewRequest(http.MethodGet, "/library?dir=FieldManuals", nil)
	reqDir.RemoteAddr = "192.168.1.40:1111"
	wDir := httptest.NewRecorder()
	mux.ServeHTTP(wDir, reqDir)
	dirBody := wDir.Body.String()
	for _, want := range []string{"notes.txt", "clip.mp4", "archive.xyz", "/view/media/library/FieldManuals/notes.txt"} {
		if !strings.Contains(dirBody, want) {
			t.Errorf("GET /library?dir=FieldManuals missing %q", want)
		}
	}

	// Built-in viewers render properly for text, video, and fallback unknown extension.
	wTxt := httptest.NewRecorder()
	mux.ServeHTTP(wTxt, httptest.NewRequest(http.MethodGet, "/view/media/library/FieldManuals/notes.txt", nil))
	if wTxt.Code != http.StatusOK || !strings.Contains(wTxt.Body.String(), "Water boiling: 1 minute.") {
		t.Errorf("expected text viewer to display notes.txt, got %d", wTxt.Code)
	}
	wVid := httptest.NewRecorder()
	mux.ServeHTTP(wVid, httptest.NewRequest(http.MethodGet, "/view/media/library/FieldManuals/clip.mp4", nil))
	if wVid.Code != http.StatusOK || !strings.Contains(wVid.Body.String(), "<video") {
		t.Errorf("expected video viewer for clip.mp4, got %d", wVid.Code)
	}
	wBin := httptest.NewRecorder()
	mux.ServeHTTP(wBin, httptest.NewRequest(http.MethodGet, "/view/media/library/FieldManuals/archive.xyz", nil))
	if wBin.Code != http.StatusOK || !strings.Contains(wBin.Body.String(), "File type not supported") || !strings.Contains(wBin.Body.String(), `download="archive.xyz"`) {
		t.Errorf("expected download fallback viewer for archive.xyz, got %d", wBin.Code)
	}

	// Raw /media/ endpoint supports HTTP Range streaming.
	reqRange := httptest.NewRequest(http.MethodGet, "/media/library/FieldManuals/notes.txt", nil)
	reqRange.Header.Set("Range", "bytes=0-4")
	wRange := httptest.NewRecorder()
	mux.ServeHTTP(wRange, reqRange)
	if wRange.Code != http.StatusPartialContent || wRange.Body.String() != "Water" {
		t.Errorf("expected 206 Range response 'Water', got %d %q", wRange.Code, wRange.Body.String())
	}

	// Peer catalog exposes nested added media files and peer path validation allows them.
	if _, _, ok := validatePeerRelPath("media/library/FieldManuals/notes.txt"); !ok {
		t.Errorf("expected validatePeerRelPath to allow media/library/ nested path")
	}
	if _, _, ok := validatePeerRelPath("media/library/../secret.txt"); ok {
		t.Errorf("expected validatePeerRelPath to reject traversal")
	}
	wPeer := httptest.NewRecorder()
	mux.ServeHTTP(wPeer, httptest.NewRequest(http.MethodGet, "/api/peers/catalog", nil))
	if wPeer.Code != http.StatusOK {
		t.Fatalf("GET /api/peers/catalog returned %d", wPeer.Code)
	}
	var cat PeerCatalogResponse
	if err := json.Unmarshal(wPeer.Body.Bytes(), &cat); err != nil {
		t.Fatalf("decode peer catalog: %v", err)
	}
	foundNote := false
	for _, it := range cat.Items {
		if it.RelPath == "media/library/FieldManuals/notes.txt" {
			foundNote = true
		}
	}
	if !foundNote {
		t.Errorf("expected peer catalog to include media/library/FieldManuals/notes.txt, got %+v", cat.Items)
	}

	// Admin can delete the folder inside media/library/.
	delForm := url.Values{"rel_path": {"media/library/FieldManuals"}}
	reqDel := httptest.NewRequest(http.MethodPost, "/api/library/delete", strings.NewReader(delForm.Encode()))
	reqDel.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqDel.RemoteAddr = "192.168.1.50:2222"
	wDel := httptest.NewRecorder()
	mux.ServeHTTP(wDel, reqDel)
	if wDel.Code != http.StatusSeeOther {
		t.Fatalf("expected admin folder delete redirect 303, got %d", wDel.Code)
	}
}

func TestLibraryMiniPreviewsAndBorderlessIcons(t *testing.T) {
	// All generic category fallbacks (including ZIM names) should be borderless, transparent, and non-branded.
	cases := []struct {
		name string
		cat  string
	}{
		{"wikimed_en.zim", "ZIM"},
		{"wikipedia_en.zim", "ZIM"},
		{"FieldManuals", "Folder"},
		{"photo.png", "Image"},
		{"clip.mp4", "Video"},
		{"song.mp3", "Music"},
		{"notes.txt", "Documents"},
		{"archive.bin", "File"},
	}
	for _, tc := range cases {
		svg := originBrandSVG(strings.ToLower(tc.name), tc.cat)
		if !strings.HasPrefix(svg, `<svg `) {
			t.Fatalf("%s/%s: expected svg output, got %q", tc.name, tc.cat, svg)
		}
		if strings.Contains(svg, `rx="10"`) || strings.Contains(svg, `stroke=`) {
			t.Errorf("%s/%s: expected borderless fallback SVG without outer box or stroke, got %s", tc.name, tc.cat, svg)
		}
	}

	_, mux, _ := newContentStressServer(t)
	if w := uploadTestMedia(t, mux, "127.0.0.1:4444", "Samples/diagram.svg", `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`); w.Code != http.StatusOK {
		t.Fatalf("upload diagram.svg failed: %d %s", w.Code, w.Body.String())
	}
	if w := uploadTestMedia(t, mux, "127.0.0.1:4444", "Samples/demo.mp4", "not-a-real-mp4"); w.Code != http.StatusOK {
		t.Fatalf("upload demo.mp4 failed: %d %s", w.Code, w.Body.String())
	}
	if w := uploadTestMedia(t, mux, "127.0.0.1:4444", "Samples/readme.txt", "Hello offline preview"); w.Code != http.StatusOK {
		t.Fatalf("upload readme.txt failed: %d %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/library?dir=Samples", nil)
	req.RemoteAddr = "127.0.0.1:4444"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for /library?dir=Samples, got %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`src="/media/library/Samples/diagram.svg"`,
		`library-tile-preview`,
		`<video class="library-tile-icon library-tile-preview"`,
		`library-tile-text-preview`,
		`data-preview-url="/media/library/Samples/readme.txt"`,
		`vid.duration > 120) ? 30 : 0`,
		`id="lib-add-media-files-input"`,
		`id="lib-add-media-input"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /library?dir=Samples to contain %q", want)
		}
	}
}

func TestMKVAndAnyFileTypeSupport(t *testing.T) {
	_, mux, _ := newContentStressServer(t)

	// Any file extension (including .mkv, .part, and unknown .customext) uploads cleanly.
	for _, f := range []struct {
		rel  string
		body string
	}{
		{"Mixed/movie.mkv", "fake-mkv-data"},
		{"Mixed/notes.part", "real user file ending in .part"},
		{"Mixed/blob.customext", "arbitrary bytes"},
	} {
		if w := uploadTestMedia(t, mux, "127.0.0.1:4444", f.rel, f.body); w.Code != http.StatusOK {
			t.Fatalf("upload %s failed: %d %s", f.rel, w.Code, w.Body.String())
		}
	}

	// Raw .mkv serves with explicit video/x-matroska MIME header.
	reqMKV := httptest.NewRequest(http.MethodGet, "/media/library/Mixed/movie.mkv", nil)
	wMKV := httptest.NewRecorder()
	mux.ServeHTTP(wMKV, reqMKV)
	if wMKV.Code != http.StatusOK {
		t.Fatalf("expected 200 for .mkv raw stream, got %d", wMKV.Code)
	}
	if ct := wMKV.Header().Get("Content-Type"); !strings.Contains(ct, "video/x-matroska") {
		t.Errorf("expected video/x-matroska Content-Type for .mkv, got %q", ct)
	}

	// .mkv viewer renders video player and error fallback string.
	reqMKVView := httptest.NewRequest(http.MethodGet, "/view/media/library/Mixed/movie.mkv", nil)
	wMKVView := httptest.NewRecorder()
	mux.ServeHTTP(wMKVView, reqMKVView)
	if wMKVView.Code != http.StatusOK || !strings.Contains(wMKVView.Body.String(), `<video id="mv-video"`) {
		t.Fatalf("expected video viewer for .mkv, got %d", wMKVView.Code)
	}
	if !strings.Contains(wMKVView.Body.String(), "File type not supported") {
		t.Errorf("expected .mkv viewer error fallback to say 'File type not supported'")
	}

	// User file ending in .part shows up in folder listing.
	reqDir := httptest.NewRequest(http.MethodGet, "/library?dir=Mixed", nil)
	reqDir.RemoteAddr = "127.0.0.1:4444"
	wDir := httptest.NewRecorder()
	mux.ServeHTTP(wDir, reqDir)
	if !strings.Contains(wDir.Body.String(), "notes.part") || !strings.Contains(wDir.Body.String(), "blob.customext") {
		t.Errorf("expected Mixed folder listing to include notes.part and blob.customext")
	}

	// Unsupported file viewer says "File type not supported" cleanly.
	reqUnsup := httptest.NewRequest(http.MethodGet, "/view/media/library/Mixed/blob.customext", nil)
	wUnsup := httptest.NewRecorder()
	mux.ServeHTTP(wUnsup, reqUnsup)
	bodyUnsup := wUnsup.Body.String()
	if wUnsup.Code != http.StatusOK || !strings.Contains(bodyUnsup, "File type not supported") {
		t.Fatalf("expected 'File type not supported' for .customext, got %d", wUnsup.Code)
	}
	if strings.Contains(bodyUnsup, "No built-in preview") {
		t.Errorf("unexpected old fallback copy still present")
	}

	if got := parseFFmpegMajorVersion("ffmpeg version 8.1.2-full_build-www.gyan.dev"); got != 8 {
		t.Errorf("expected major 8, got %d", got)
	}
	if got := parseFFmpegMajorVersion("ffmpeg version N-55702-g920046a"); got != 0 {
		t.Errorf("expected major 0 for legacy N- build, got %d", got)
	}
}

func TestPeerViewStaysInsideLocalHostShell(t *testing.T) {
	srv, mux, _ := newContentStressServer(t)

	// Set a distinct local host reader theme so we verify peer theme is overridden.
	if err := srv.saveSettings(map[string]string{"reader_theme": "sepia"}); err != nil {
		t.Fatalf("save reader_theme: %v", err)
	}

	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/library/notes.txt":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("Hello from peer Ark"))
		case "/media/library/clip.mkv":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("raw-mkv-bytes"))
		case "/read/zim/wiki/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><head><script>var SERVER_THEME = "dark";</script></head><body><a href="/library">Library</a><a href="/view/media/library/notes.txt">Notes</a></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer peerSrv.Close()

	peerID := "peer-test-123"
	srv.discoveredPeers.Store(peerSrv.URL, discoveredPeerRecord{
		InstanceID: peerID,
		BaseURL:    peerSrv.URL,
		Name:       "Cabin Ark",
		PeerType:   "ark",
	})
	srv.peerByID.Store(peerID, peerSrv.URL)

	// 1. Peer text file renders inside local host shell with System & Settings tabs.
	reqTxt := httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/media/library/notes.txt", nil)
	reqTxt.RemoteAddr = "127.0.0.1:5000"
	wTxt := httptest.NewRecorder()
	mux.ServeHTTP(wTxt, reqTxt)
	txtBody := wTxt.Body.String()
	if wTxt.Code != http.StatusOK {
		t.Fatalf("expected 200 for peer text view, got %d: %s", wTxt.Code, txtBody)
	}
	for _, want := range []string{`href="/system"`, `href="/settings"`, "Hello from peer Ark", "From Cabin Ark", `/peer/` + peerID + `/media/library/notes.txt`} {
		if !strings.Contains(txtBody, want) {
			t.Errorf("peer text view missing %q", want)
		}
	}

	// 2. Peer .mkv prefers local host ffmpeg peer-stream (with peer transcode fallback) and overrides octet-stream MIME.
	reqMKV := httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/media/library/clip.mkv", nil)
	reqMKV.RemoteAddr = "127.0.0.1:5000"
	wMKV := httptest.NewRecorder()
	mux.ServeHTTP(wMKV, reqMKV)
	mkvBody := wMKV.Body.String()
	wantPrimary := `data-transcode="/api/media/peer-stream/` + peerID + `/library/clip.mkv"`
	wantAlt := `data-transcode-alt="/peer/` + peerID + `/api/media/stream/library/clip.mkv"`
	if resolveBestFFmpeg().ffmpegPath != "" {
		if wMKV.Code != http.StatusOK || !strings.Contains(mkvBody, wantPrimary) || !strings.Contains(mkvBody, wantAlt) {
			t.Fatalf("expected local peer-stream + alt transcode URLs, got %d", wMKV.Code)
		}
	} else if wMKV.Code != http.StatusOK || !strings.Contains(mkvBody, `data-transcode="/peer/`+peerID+`/api/media/stream/library/clip.mkv"`) {
		t.Fatalf("expected fallback peer transcode URL when local ffmpeg absent, got %d", wMKV.Code)
	}
	wRawMKV := httptest.NewRecorder()
	mux.ServeHTTP(wRawMKV, httptest.NewRequest(http.MethodGet, "/peer/"+peerID+"/media/library/clip.mkv", nil))
	if wRawMKV.Code != http.StatusOK || !strings.Contains(wRawMKV.Header().Get("Content-Type"), "video/x-matroska") {
		t.Errorf("expected peer proxy to override octet-stream to video/x-matroska for .mkv, got %d %q", wRawMKV.Code, wRawMKV.Header().Get("Content-Type"))
	}

	// 3. Direct /peer/<id>/view/media/... redirects into local /peer-view/<id>/media/...
	reqRedir := httptest.NewRequest(http.MethodGet, "/peer/"+peerID+"/view/media/library/notes.txt", nil)
	wRedir := httptest.NewRecorder()
	mux.ServeHTTP(wRedir, reqRedir)
	if wRedir.Code != http.StatusFound || wRedir.Header().Get("Location") != "/peer-view/"+peerID+"/media/library/notes.txt" {
		t.Fatalf("expected 302 redirect to /peer-view/, got %d %q", wRedir.Code, wRedir.Header().Get("Location"))
	}

	// 4. Peer ZIM renders inside local shell iframe with System & Settings tabs.
	reqZIMWrap := httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/read/zim/wiki/?title=Wiki", nil)
	reqZIMWrap.RemoteAddr = "127.0.0.1:5000"
	wZIMWrap := httptest.NewRecorder()
	mux.ServeHTTP(wZIMWrap, reqZIMWrap)
	zimWrapBody := wZIMWrap.Body.String()
	if wZIMWrap.Code != http.StatusOK {
		t.Fatalf("expected 200 for peer ZIM wrapper, got %d", wZIMWrap.Code)
	}
	for _, want := range []string{`href="/system"`, `href="/settings"`, `<iframe class="mv-pdf-frame"`, `src="/peer/` + peerID + `/read/zim/wiki/?title=Wiki"`} {
		if !strings.Contains(zimWrapBody, want) {
			t.Errorf("peer ZIM wrapper missing %q", want)
		}
	}

	// 5. Proxied peer ZIM HTML adopts local host theme, rewrites /view/media/ -> /peer-view/, and exits iframe on /library.
	reqZIMProxy := httptest.NewRequest(http.MethodGet, "/peer/"+peerID+"/read/zim/wiki/", nil)
	wZIMProxy := httptest.NewRecorder()
	mux.ServeHTTP(wZIMProxy, reqZIMProxy)
	zimProxyBody := wZIMProxy.Body.String()
	if wZIMProxy.Code != http.StatusOK {
		t.Fatalf("expected 200 for proxied peer ZIM, got %d", wZIMProxy.Code)
	}
	for _, want := range []string{`var SERVER_THEME = "sepia";`, `target="_top" href="/library"`, `"/peer-view/` + peerID + `/media/library/notes.txt"`} {
		if !strings.Contains(zimProxyBody, want) {
			t.Errorf("proxied peer ZIM missing %q in %s", want, zimProxyBody)
		}
	}

	// 6. Reject traversal and mismatched external URLs.
	wBadExt := httptest.NewRecorder()
	mux.ServeHTTP(wBadExt, httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/?url=https://evil.example/", nil))
	if wBadExt.Code != http.StatusForbidden {
		t.Errorf("expected 403 for mismatched external peer URL, got %d", wBadExt.Code)
	}
	wBadPath := httptest.NewRecorder()
	mux.ServeHTTP(wBadPath, httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/media/%2e%2e/%2e%2e/secret", nil))
	if wBadPath.Code != http.StatusNotFound && wBadPath.Code != http.StatusForbidden {
		t.Errorf("expected 403/404 for encoded traversal peer-view path, got %d", wBadPath.Code)
	}
	wBadSeg := httptest.NewRecorder()
	mux.ServeHTTP(wBadSeg, httptest.NewRequest(http.MethodGet, "/peer-view/"+peerID+"/settings", nil))
	if wBadSeg.Code != http.StatusForbidden {
		t.Errorf("expected 403 for disallowed peer-view path /settings, got %d", wBadSeg.Code)
	}
}

func TestPeerDedupOPDSGuardAndMKVCache(t *testing.T) {
	srv, mux, dataDir := newContentStressServer(t)

	// 1. Root-level media/library/ file must appear EXACTLY ONCE in /api/peers/catalog.
	if w := uploadTestMedia(t, mux, "127.0.0.1:4444", "root_movie.mkv", "mkv-bytes"); w.Code != http.StatusOK {
		t.Fatalf("upload root_movie.mkv failed: %d", w.Code)
	}
	wCat := httptest.NewRecorder()
	mux.ServeHTTP(wCat, httptest.NewRequest(http.MethodGet, "/api/peers/catalog", nil))
	var cat PeerCatalogResponse
	if err := json.Unmarshal(wCat.Body.Bytes(), &cat); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	count := 0
	for _, it := range cat.Items {
		if it.RelPath == "media/library/root_movie.mkv" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected root_movie.mkv exactly once in peer catalog, got %d", count)
	}

	// 2. Ark's own /opds feed must never be treated as a generic OPDS peer,
	//    and a known Ark peer must never be downgraded to OPDS on transient failure.
	arkFlaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/peers/catalog" {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/opds" {
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Cabin Ark — OPDS Catalog</title><entry><title>All E-Books</title><link rel="subsection" type="application/atom+xml;profile=opds-catalog" href="/opds/all"/></entry></feed>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer arkFlaky.Close()
	srv.discoveredPeers.Store("ark-flaky-id", discoveredPeerRecord{
		InstanceID: "ark-flaky-id",
		Name:       "Cabin Ark",
		PeerType:   "ark",
		BaseURL:    arkFlaky.URL,
		LastSeen:   time.Now(),
	})
	if _, ok := srv.fetchOPDSPeer(context.Background(), arkFlaky.URL, "opds", "OPDS", []string{"/opds"}); ok {
		t.Errorf("expected fetchOPDSPeer to reject Ark's own /opds feed")
	}
	if view, ok := srv.probeAnyPeerHub(context.Background(), arkFlaky.URL); ok && view.PeerType != "ark" {
		t.Errorf("expected known Ark peer never to downgrade to %q", view.PeerType)
	}

	// 3. parseOPDSCatalogXML skips subsection Atom links and deduplicates items.
	opdsXML := []byte(`<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Books</title>
		<entry><title>Nav</title><link rel="subsection" type="application/atom+xml" href="/opds/all"/></entry>
		<entry><title>Manual</title><link rel="http://opds-spec.org/acquisition" type="application/pdf" href="/opds/files/manual.pdf"/></entry>
		<entry><title>Manual Dup</title><link rel="http://opds-spec.org/acquisition" type="application/pdf" href="/opds/files/manual.pdf"/></entry>
	</feed>`)
	_, opdsItems, ok := parseOPDSCatalogXML(opdsXML, "Books")
	if !ok || len(opdsItems) != 1 || opdsItems[0].OpenURL != "/opds/files/manual.pdf" {
		t.Errorf("expected 1 deduplicated acquisition item, got ok=%v items=%+v", ok, opdsItems)
	}

	// 4. MKV faststart cache helpers and HTTP 206 Range serving.
	if got := parseFFmpegOutTimeSec("00:01:23.500000"); got < 83.4 || got > 83.6 {
		t.Errorf("expected ~83.5s, got %v", got)
	}
	if isValidCacheKey("../bad") || isValidCacheKey("ABCDEF012345678901234567") {
		t.Errorf("expected invalid cache keys to be rejected")
	}
	cacheKey := mkvCacheKey("test-sample")
	cacheDir := filepath.Join(dataDir, "media", ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheDir, "mkv-"+cacheKey+".mp4"), []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatal(err)
	}
	reqRange := httptest.NewRequest(http.MethodGet, "/api/media/cache/"+cacheKey+".mp4", nil)
	reqRange.Header.Set("Range", "bytes=0-3")
	wRange := httptest.NewRecorder()
	mux.ServeHTTP(wRange, reqRange)
	if wRange.Code != http.StatusPartialContent || wRange.Body.String() != "0123" {
		t.Errorf("expected HTTP 206 '0123' from cached MP4, got %d %q", wRange.Code, wRange.Body.String())
	}

	// 5. Verify buildVideoEncodeArgs uses stream-copy for 8-bit h264, GPU encoder when detected, and ultrafast CPU fallback.
	if got := buildVideoEncodeArgs(ffmpegInfo{hwEncoder: "h264_amf"}, "h264", "yuv420p"); strings.Join(got, " ") != "-c:v copy" {
		t.Errorf("expected copy for 8-bit h264, got %v", got)
	}
	if got := buildVideoEncodeArgs(ffmpegInfo{hwEncoder: "h264_amf"}, "hevc", "yuv420p10le"); got[1] != "h264_amf" {
		t.Errorf("expected h264_amf for HEVC 10-bit, got %v", got)
	}
	if got := buildVideoEncodeArgs(ffmpegInfo{}, "hevc", "yuv420p10le"); got[1] != "libx264" || got[3] != "ultrafast" {
		t.Errorf("expected libx264 ultrafast CPU fallback, got %v", got)
	}
}
