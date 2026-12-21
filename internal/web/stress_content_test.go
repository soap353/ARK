package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/xml"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ark/internal/ai"
	"ark/internal/jobs"
	"ark/internal/kiwix"

	_ "modernc.org/sqlite"
)

func newContentStressServer(t *testing.T) (*Server, *http.ServeMux, string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "stress.db")
	db, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT DEFAULT 'pending', progress REAL DEFAULT 0, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP, completed_at DATETIME);
		CREATE TABLE IF NOT EXISTS catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE IF NOT EXISTS app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
		CREATE TABLE IF NOT EXISTS lan_clients (ip TEXT PRIMARY KEY, assigned_name TEXT DEFAULT '', can_rename INTEGER DEFAULT 0, banned INTEGER DEFAULT 0, is_admin INTEGER DEFAULT 0, blocked_features TEXT DEFAULT '', first_seen TEXT DEFAULT '', last_seen TEXT DEFAULT '');
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}
	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	return srv, mux, tmpDir
}

func TestStressPathTraversalGuards(t *testing.T) {
	_, mux, _ := newContentStressServer(t)

	badPaths := []string{
		"/maps/files/../../etc/passwd.pmtiles",
		"/maps/files/..%2f..%2fsecret.pmtiles",
		"/maps/files/sub/test.pmtiles",
		"/maps/files/test.txt",
		"/api/maps/tilejson?name=../../secret",
		"/api/maps/tilejson?name=a/b",
		"/maps/tiles/-1/0/0.mvt",
		"/maps/tiles/99/0/0.mvt",
		"/maps/tiles/1/a/b.mvt",
		"/read/zim/../../etc/passwd",
		"/api/lan-drop/file/..%2f..%2fsecret",
		"/opds/files/media/../../secret.pdf",
		"/opds/files/zim/test.zim",
		"/standalone/../settings",
		"/standalone/does-not-exist.html",
	}

	for _, p := range badPaths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Errorf("expected non-200 for traversal/invalid path %q, got 200", p)
		}
	}
}

func TestStressEvalAskMathToolAndMojibakeFree(t *testing.T) {
	cases := []struct {
		query string
		want  string
	}{
		{"72°F to C", "°C"},
		{"100°C to F", "°F"},
		{"10 mg/kg for 70 kg", "×"},
		{"100 Ah 12 V battery", "×"},
		{"146.52 MHz dipole", "≈"},
	}
	for _, tc := range cases {
		got := evalAskMathTool(tc.query)
		if !strings.Contains(got, tc.want) {
			t.Errorf("evalAskMathTool(%q) = %q, want substring %q", tc.query, got, tc.want)
		}
		if strings.Contains(got, "Â") || strings.Contains(got, "Ã") || strings.Contains(got, "â€") || strings.Contains(got, "â‰") {
			t.Errorf("evalAskMathTool(%q) contains mojibake: %q", tc.query, got)
		}
	}
}

func TestStressThinkingModeTopKAboveEight(t *testing.T) {
	srv, _, tmpDir := newContentStressServer(t)
	ctx := context.Background()
	if err := ai.EnsureSchema(ctx, srv.db); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	for i := 1; i <= 14; i++ {
		p := filepath.Join(tmpDir, fmt.Sprintf("note-%d.md", i))
		content := fmt.Sprintf("Survival water purification protocol note %d discusses boiling and ceramic filtration.", i)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write note %d: %v", i, err)
		}
		if _, err := ai.IndexSource(ctx, srv.db, ai.Conn{}, "note", p, fmt.Sprintf("Note %d", i), nil); err != nil {
			t.Fatalf("index note %d: %v", i, err)
		}
	}

	req := &aiChatRequest{
		Question:     "water purification boiling filtration",
		Scope:        "notes",
		ThinkingMode: true,
		TopK:         12,
	}
	_, _, candidates := srv.assembleAIChatContext(ctx, req, nil, 1200)
	if len(candidates) <= 8 {
		t.Fatalf("expected Thinking mode topK=12 to return >8 candidates, got %d", len(candidates))
	}
	if len(candidates) > 12 {
		t.Fatalf("expected at most 12 candidates, got %d", len(candidates))
	}
}

func TestStressConcurrentLANDropAndMeshWrites(t *testing.T) {
	srv, mux, _ := newContentStressServer(t)
	srv.ensureLANDropTable()
	srv.ensureMeshTables()

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		i := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			form := url.Values{
				"author":   {"Tester"},
				"category": {"Note"},
				"message":  {fmt.Sprintf("concurrent drop %d", i)},
			}
			req := httptest.NewRequest(http.MethodPost, "/api/lan-drop/post?ajax=1", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Accept", "application/json")
			req.RemoteAddr = "127.0.0.1:40000"
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("lan-drop post %d got status %d: %s", i, rec.Code, rec.Body.String())
			}
		}()
		go func() {
			defer wg.Done()
			form := url.Values{
				"protocol":  {"meshtastic"},
				"direction": {"rx"},
				"from_id":   {fmt.Sprintf("!node%d", i)},
				"from_name": {fmt.Sprintf("Node %d", i)},
				"body":      {fmt.Sprintf("mesh hello %d", i)},
				"packet_id": {fmt.Sprintf("pkt-%d", i)},
			}
			req := httptest.NewRequest(http.MethodPost, "/api/mesh/message", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.RemoteAddr = "127.0.0.1:40001"
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("mesh message %d got status %d: %s", i, rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()

	if posts := srv.fetchLANDropPosts(100); len(posts) != 12 {
		t.Errorf("expected 12 lan drop posts, got %d", len(posts))
	}
	if msgs := srv.listMeshMessages(100, "", ""); len(msgs) != 12 {
		t.Errorf("expected 12 mesh messages, got %d", len(msgs))
	}
}

func TestStressLANDropFilenameAndDeviceLabel(t *testing.T) {
	if got := sanitizeLANDropFilename(`..\..\evil<script>.txt`); strings.Contains(got, "..") || strings.Contains(got, "<") || strings.Contains(got, `\`) {
		t.Errorf("unsafe sanitized filename: %q", got)
	}
	srv, _, _ := newContentStressServer(t)
	srv.lanClients.Store("192.168.1.50", lanClientRecord{
		Addr:     "192.168.1.50",
		Device:   "iPhone",
		LastSeen: time.Now(),
	})
	devs := srv.buildConnectedDevices(nil)
	for _, d := range devs {
		if strings.Contains(d.Label, "Ã") || strings.Contains(d.Label, "Â") {
			t.Errorf("device label has mojibake: %q", d.Label)
		}
		if d.Addr == "192.168.1.50" && d.Label != "iPhone · 192.168.1.50" {
			t.Errorf("unexpected label: %q", d.Label)
		}
	}
}

func TestStressOPDSAndStandaloneAndPresets(t *testing.T) {
	_, mux, _ := newContentStressServer(t)

	for _, ep := range []string{"/opds", "/opds/media", "/opds/all", "/opds/zim", "/opds/search?q=test"} {
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("OPDS %s returned %d", ep, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "Ã") || strings.Contains(body, "â€") {
			t.Errorf("OPDS %s contains mojibake: %s", ep, body)
		}
		var doc any
		if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Errorf("OPDS %s invalid XML: %v", ep, err)
		}
	}

	// Verify every standalone page renders cleanly with required offline helpers and current features.
	for _, tc := range []struct {
		path string
		want []string
		ban  []string
	}{
		{"/standalone/offline.html", []string{"Calculators, Celestial", "Remedy, Triage &amp; Survival", "Network Scanner", "LoRa Radio", "Offline ZIM"}, nil},
		{"/standalone/tools.html?inline=1", []string{"ARK_STANDALONE", "arkEscapeHTML", "tab-sci", "sci-keypad", "arkMathEval", "gcZoomFit", "gcExportPNG", "sciToggleDMS"}, nil},
		{"/standalone/field-guide.html?inline=1", []string{"ARK_STANDALONE", "arkEscapeHTML", "fg-remedy-panel", "fg-triage-panel", "fg-survival-panel", "fg-print-sheet", "dataset.conds"}, []string{"getElementById('fg-cond')"}},
		{"/standalone/lora.html?inline=1", []string{"ARK_STANDALONE", "arkEscapeHTML", "ArkMesh", "stConnectUSB", "stConnectBLE"}, nil},
		{"/standalone/network.html?inline=1", []string{"ARK_STANDALONE", "arkEscapeHTML"}, nil},
		{"/standalone/library.html?inline=1", []string{"ARK_STANDALONE", "arkEscapeHTML", "st-file", "st-frame"}, []string{"<strong>' + entry.title + '</strong>"}},
		{"/standalone/sw.js", []string{"ark-offline-v3", "/standalone/tools.html?inline=1", "/standalone/field-guide.html?inline=1", "/standalone/network.html?inline=1"}, nil},
		{"/standalone/manifest.json", []string{`"start_url": "/standalone/offline.html"`}, nil},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("standalone %s returned %d", tc.path, rec.Code)
			continue
		}
		b := rec.Body.String()
		for _, w := range tc.want {
			if !strings.Contains(b, w) {
				t.Errorf("standalone %s missing %q", tc.path, w)
			}
		}
		for _, bn := range tc.ban {
			if strings.Contains(b, bn) {
				t.Errorf("standalone %s still contains obsolete %q", tc.path, bn)
			}
		}
	}

	for _, tier := range []kiwix.PresetTier{kiwix.TierWikipediaTop100, kiwix.TierWikipediaMini, kiwix.TierWikipediaNoPics, kiwix.TierWikipediaFull} {
		if strings.Contains(tier.Name, "â€") || !strings.Contains(tier.Name, "—") {
			t.Errorf("preset tier name mojibake: %q", tier.Name)
		}
	}
}

type stressNoopRunner struct{}

func (stressNoopRunner) Run(ctx context.Context, j *jobs.Job, p jobs.ProgressFunc) error {
	return nil
}

func TestStressQueueManagerRestartable(t *testing.T) {
	srv, _, _ := newContentStressServer(t)
	store := jobs.NewJobStore(srv.db)
	if err := store.EnsureTable(context.Background()); err != nil {
		t.Fatalf("EnsureTable: %v", err)
	}
	qm := jobs.NewQueueManager(store, jobs.QueueConfig{MaxDownloads: 1, MaxEncodes: 1, MaxIndexes: 1})
	qm.RegisterRunner(jobs.TypeDownload, stressNoopRunner{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	qm.Start(ctx)
	qm.Stop()
	// Calling Start a second time after Stop must work (stopCh recreated).
	qm.Start(ctx)
	defer qm.Stop()

	if err := qm.Submit(ctx, &jobs.Job{ID: "restart-test-1", Type: jobs.TypeDownload, Target: "http://example.invalid"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := store.Get(ctx, "restart-test-1"); err == nil && j != nil && j.Status == jobs.StatusDone {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected restarted QueueManager to process job restart-test-1 to done")
}

func TestStressKiwixFetchRejectsBadScheme(t *testing.T) {
	_, err := kiwix.FetchOPDSFeed(context.Background(), nil, "file:///etc/passwd", kiwix.FilterParams{})
	if err == nil {
		t.Fatalf("expected error for file:// scheme in FetchOPDSFeed")
	}
}

func TestStressNetworkAppAndMapPinsAndOnlineUsers(t *testing.T) {
	srv, _, _ := newContentStressServer(t)

	// 1. Built-in Network Scanner app loads in fetchApps()
	installed, _ := srv.fetchApps()
	foundNet := false
	for _, a := range installed {
		if a.ID == "network" && a.ProxyMode == "native" && a.OpenURL == "/network" && a.Status == "running" {
			foundNet = true
			break
		}
	}
	if !foundNet {
		t.Fatalf("expected native network app in installed apps, got %+v", installed)
	}

	// 2. Map pins save & sanitize custom color + icon
	form := url.Values{
		"format":   {"json"},
		"title":    {"Relay Ridge"},
		"lat":      {"40.7128"},
		"lng":      {"-74.0060"},
		"category": {"waypoint"},
		"color":    {"#7c3aed"},
		"icon":     {"radio"},
		"note":     {"Line of sight"},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/maps/pins", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	srv.handleAPIMapPins(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("save pin status=%d body=%s", rec.Code, rec.Body.String())
	}
	pins := srv.listMapPins()
	if len(pins) != 1 || pins[0].Color != "#7C3AED" || pins[0].Icon != "radio" {
		t.Fatalf("unexpected saved pin color/icon: %+v", pins)
	}
	if sanitizePinColor("javascript:alert(1)") != "" || sanitizePinIcon("bad<script>") != "pin" {
		t.Fatalf("pin sanitizer failed")
	}

	// 3. buildConnectedDevices includes ChosenName and DeviceName/DeviceKind
	srv.lanClients.Store("192.168.1.44", lanClientRecord{
		Addr:     "192.168.1.44",
		Device:   "iPhone",
		LastSeen: time.Now(),
	})
	_, _ = srv.db.Exec(`INSERT INTO lan_clients (ip, assigned_name, first_seen, last_seen) VALUES ('192.168.1.44', 'Alex', '2026-12-20 12:00:00', '2026-12-20 12:00:00')`)
	devs := srv.buildConnectedDevices(nil)
	foundDev := false
	for _, d := range devs {
		if d.Addr == "192.168.1.44" && d.ChosenName == "Alex" && d.DeviceKind == "iPhone" && d.Online {
			foundDev = true
			break
		}
	}
	if !foundDev {
		t.Fatalf("expected online device with ChosenName=Alex and DeviceKind=iPhone, got %+v", devs)
	}

	// 4. Rendered HTML checks for /, /lan-drop, /maps, and /a/network
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	for _, tc := range []struct {
		path string
		want []string
		ban  []string
	}{
		{"/", []string{"Network Scanner", `href="/network"`}, []string{`href="/network" class="sidebar-link`}},
		{"/lan-drop", []string{"ld-online-panel", "ld-users-list", "Alex", "192.168.1.44", "iPhone"}, nil},
		{"/maps", []string{"pin-mini-menu", "map-flyto-form", "map-flyto-input"}, []string{"Save Waypoint", "pin-save-form"}},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", tc.path, w.Code)
		}
		body := w.Body.String()
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s missing %q", tc.path, want)
			}
		}
		for _, ban := range tc.ban {
			if strings.Contains(body, ban) {
				t.Errorf("GET %s unexpectedly contains %q", tc.path, ban)
			}
		}
	}
}

func TestStressOfflineModeAndMergedStandaloneButtons(t *testing.T) {
	srv, _, _ := newContentStressServer(t)
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// Verify stray separate ">iPhone Offline<" button is gone on Library, Field Guide, and Mesh
	for _, p := range []string{"/library", "/field-guide", "/mesh"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", p, w.Code)
		}
		if strings.Contains(w.Body.String(), ">iPhone Offline<") {
			t.Errorf("GET %s still has separate >iPhone Offline< button", p)
		}
	}

	// Online by default: /get-content visible in sidebar, /kiwix tab removed
	rOn := httptest.NewRequest(http.MethodGet, "/", nil)
	rOn.RemoteAddr = "127.0.0.1:54321"
	wOn := httptest.NewRecorder()
	mux.ServeHTTP(wOn, rOn)
	if !strings.Contains(wOn.Body.String(), `href="/get-content"`) || strings.Contains(wOn.Body.String(), `href="/kiwix"`) {
		t.Fatalf("expected /get-content link and no /kiwix tab in online mode")
	}

	// Flip to offline mode via netOnline=false
	srv.netOnline.Store(false)
	for _, tc := range []struct {
		path string
		want []string
		ban  []string
	}{
		{"/", []string{"Offline Mode"}, []string{`href="/get-content"`, `href="/kiwix"`}},
		{"/library", []string{"Standalone Reader"}, []string{">Check ZIM Updates<", `href="/kiwix"`, `href="/get-content"`}},
		{"/maps", []string{"pins-drawer", "pins-drawer-tab"}, []string{"+ Get Maps", `id="extract-maps"`}},
		{"/settings", []string{"offline_mode_force", "Offline Mode active"}, []string{`id="gh-update-form"`}},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("offline GET %s status=%d", tc.path, w.Code)
		}
		body := w.Body.String()
		for _, want := range tc.want {
			if !strings.Contains(body, want) {
				t.Errorf("offline GET %s missing %q", tc.path, want)
			}
		}
		for _, ban := range tc.ban {
			if strings.Contains(body, ban) {
				t.Errorf("offline GET %s unexpectedly contains %q", tc.path, ban)
			}
		}
	}

	// /api/system/connectivity reflects offline_mode=true
	rc := httptest.NewRequest(http.MethodGet, "/api/system/connectivity", nil)
	rc.RemoteAddr = "127.0.0.1:54321"
	wc := httptest.NewRecorder()
	mux.ServeHTTP(wc, rc)
	if wc.Code != http.StatusOK || !strings.Contains(wc.Body.String(), `"offline_mode":true`) {
		t.Fatalf("unexpected connectivity response: code=%d body=%s", wc.Code, wc.Body.String())
	}
}

func TestStressSevenFeatures(t *testing.T) {
	srv, mux, dataDir := newContentStressServer(t)

	// #5 Feed pinning + hashtag extraction
	tags := extractHashtags("Check #Water tank and #MED-kit near #water! not#aTag")
	if len(tags) != 2 || tags[0] != "water" || tags[1] != "med-kit" {
		t.Fatalf("unexpected extractHashtags: %+v", tags)
	}
	_, _ = srv.db.Exec(`INSERT INTO lan_posts (id, author, category, message, remote_addr) VALUES ('p1','Host','Note','Older #water','127.0.0.1'), ('p2','Host','Note','Newer msg','127.0.0.1')`)
	pinReq := httptest.NewRequest(http.MethodPost, "/api/lan-drop/pin?ajax=1", strings.NewReader("id=p1"))
	pinReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pinReq.Header.Set("Accept", "application/json")
	pinReq.RemoteAddr = "127.0.0.1:54321"
	pinRec := httptest.NewRecorder()
	mux.ServeHTTP(pinRec, pinReq)
	if pinRec.Code != http.StatusOK || !strings.Contains(pinRec.Body.String(), `"pinned":true`) {
		t.Fatalf("pin post failed: code=%d body=%s", pinRec.Code, pinRec.Body.String())
	}
	posts := srv.fetchLANDropPosts(10)
	if len(posts) < 2 || posts[0].ID != "p1" || !posts[0].Pinned {
		t.Fatalf("expected pinned post p1 first, got %+v", posts)
	}

	// #8 Storage Analyzer + duplicate ZIM detection
	zimDir := filepath.Join(dataDir, "zim")
	_ = os.MkdirAll(zimDir, 0o755)
	_ = os.WriteFile(filepath.Join(zimDir, "demo_en_maxi_2026-01.zim"), make([]byte, 2048), 0o644)
	_ = os.WriteFile(filepath.Join(zimDir, "demo_en_maxi_2026-06.zim"), make([]byte, 4096), 0o644)
	repReq := httptest.NewRequest(http.MethodGet, "/api/storage/analyze", nil)
	repReq.RemoteAddr = "127.0.0.1:54321"
	repRec := httptest.NewRecorder()
	mux.ServeHTTP(repRec, repReq)
	if repRec.Code != http.StatusOK || !strings.Contains(repRec.Body.String(), "demo_en_maxi_2026-01.zim") {
		t.Fatalf("storage analyze failed: code=%d body=%s", repRec.Code, repRec.Body.String())
	}

	// #20 Elevation API graceful fallback + synthetic SRTM3 check
	elReq := httptest.NewRequest(http.MethodPost, "/api/maps/elevation", strings.NewReader(`{"points":[[40.5,-74.5]]}`))
	elReq.Header.Set("Content-Type", "application/json")
	elRec := httptest.NewRecorder()
	mux.ServeHTTP(elRec, elReq)
	if elRec.Code != http.StatusOK || !strings.Contains(elRec.Body.String(), `"has_dem":false`) {
		t.Fatalf("expected graceful has_dem:false, got %d %s", elRec.Code, elRec.Body.String())
	}

	// Render checks for /field-guide, /system, /maps, /ask (#2, #3, #4, #8, #20) and removed /wiki
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/field-guide", []string{"fg-print-sheet", "fgPrintFlow"}},
		{"/tools", []string{"tab-sci", "sci-keypad", "arkMathEval", "gcZoomFit", "gcExportPNG", "gc-opt-polar"}},
		{"/ask", []string{"ark_ai_model", "ark_ai_ctx", "ark_ai_scope", "ark_ai_sources_only", "ark_ai_protocol_mode", "262144"}},
		{"/system", []string{"Storage Analyzer", "demo_en_maxi_2026-01.zim"}},
		{"/maps", []string{"btn-measure", "btn-route", "pin-export-select", "pin-import-file", "map-route-panel", "draggable: true", "Drag to move Start (A)"}},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.RemoteAddr = "127.0.0.1:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", tc.path, w.Code)
		}
		for _, want := range tc.want {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("GET %s missing %q", tc.path, want)
			}
		}
	}
	wReq := httptest.NewRequest(http.MethodGet, "/wiki", nil)
	wReq.RemoteAddr = "127.0.0.1:54321"
	wRec := httptest.NewRecorder()
	mux.ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusNotFound {
		t.Fatalf("expected GET /wiki 404 after removal, got %d", wRec.Code)
	}
}

func TestStressGzipStaticAssetsAndLogoPNG(t *testing.T) {
	_, mux, _ := newContentStressServer(t)

	assets := []struct {
		path string
		wantCT string
		needle string
	}{
		{"/static/htmx.min.js", "application/javascript; charset=utf-8", "htmx"},
		{"/static/vendor/katex.min.js", "application/javascript; charset=utf-8", "katex"},
		{"/static/vendor/maps/maplibre-gl.css", "text/css; charset=utf-8", "maplibregl"},
	}

	for _, tc := range assets {
		// With Accept-Encoding: gzip -> raw gzip payload
		reqGz := httptest.NewRequest(http.MethodGet, tc.path, nil)
		reqGz.Header.Set("Accept-Encoding", "gzip, deflate")
		recGz := httptest.NewRecorder()
		mux.ServeHTTP(recGz, reqGz)
		if recGz.Code != http.StatusOK {
			t.Fatalf("GET %s (gzip) status=%d", tc.path, recGz.Code)
		}
		if got := recGz.Header().Get("Content-Encoding"); got != "gzip" {
			t.Errorf("GET %s (gzip) Content-Encoding=%q, want gzip", tc.path, got)
		}
		if got := recGz.Header().Get("Content-Type"); got != tc.wantCT {
			t.Errorf("GET %s (gzip) Content-Type=%q, want %q", tc.path, got, tc.wantCT)
		}
		if got := recGz.Header().Get("Vary"); got != "Accept-Encoding" {
			t.Errorf("GET %s (gzip) Vary=%q, want Accept-Encoding", tc.path, got)
		}
		gr, err := gzip.NewReader(bytes.NewReader(recGz.Body.Bytes()))
		if err != nil {
			t.Fatalf("GET %s (gzip) invalid gzip body: %v", tc.path, err)
		}
		gunzipped, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("GET %s (gzip) read error: %v", tc.path, err)
		}

		// Without Accept-Encoding: gzip -> plain payload matching gunzipped bytes
		reqPlain := httptest.NewRequest(http.MethodGet, tc.path, nil)
		recPlain := httptest.NewRecorder()
		mux.ServeHTTP(recPlain, reqPlain)
		if recPlain.Code != http.StatusOK {
			t.Fatalf("GET %s (plain) status=%d", tc.path, recPlain.Code)
		}
		if got := recPlain.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("GET %s (plain) unexpected Content-Encoding=%q", tc.path, got)
		}
		if got := recPlain.Header().Get("Content-Type"); got != tc.wantCT {
			t.Errorf("GET %s (plain) Content-Type=%q, want %q", tc.path, got, tc.wantCT)
		}
		if !bytes.Equal(recPlain.Body.Bytes(), gunzipped) {
			t.Errorf("GET %s plain body (%d bytes) != gunzipped body (%d bytes)", tc.path, recPlain.Body.Len(), len(gunzipped))
		}
		if !strings.Contains(string(gunzipped), tc.needle) {
			t.Errorf("GET %s content missing %q", tc.path, tc.needle)
		}
	}

	// Verify /static/ark-logo.png decodes cleanly as a valid PNG under 40 KB
	logoReq := httptest.NewRequest(http.MethodGet, "/static/ark-logo.png", nil)
	logoRec := httptest.NewRecorder()
	mux.ServeHTTP(logoRec, logoReq)
	if logoRec.Code != http.StatusOK {
		t.Fatalf("GET /static/ark-logo.png status=%d", logoRec.Code)
	}
	if logoRec.Body.Len() >= 40*1024 {
		t.Errorf("expected optimized ark-logo.png < 40KB, got %d bytes", logoRec.Body.Len())
	}
	img, err := png.Decode(bytes.NewReader(logoRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("ark-logo.png failed png.Decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 512 || b.Dy() != 512 {
		t.Errorf("expected ark-logo.png 512x512, got %dx%d", b.Dx(), b.Dy())
	}
}
