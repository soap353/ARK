package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"ark/catalog"
	"ark/internal/ai"
	"ark/internal/apps"
	"ark/internal/jobs"
	"ark/internal/system"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

func TestNewServerAndRoutes(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-web-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	dbPath := filepath.Join(tmpDir, "test_ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	// Initialize basic schema for testing
	_, err = db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`)
	if err != nil {
		t.Fatalf("failed to init schema: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	routes := []struct {
		path         string
		expectedCode int
		contains     string
	}{
		{"/healthz", http.StatusOK, `"status":"ok"`},
		{"/", http.StatusOK, "ConvertX"},
		{"/library", http.StatusOK, "Check ZIM Updates"},
		{"/kiwix", http.StatusNotFound, `id="nf-canvas"`},
		{"/get-content", http.StatusOK, "Download Prepper Starter Pack"},
		{"/field-guide", http.StatusOK, "Search Remedy"},
		{"/apps", http.StatusNotFound, `id="nf-canvas"`},
		{"/ask", http.StatusOK, "Knowledge Index"},
		{"/jobs", http.StatusSeeOther, ""},
		{"/system", http.StatusOK, "CPU Usage"},
		{"/settings", http.StatusOK, "<h2>General</h2>"},
		{"/a/kiwix/", http.StatusSeeOther, ""},
		{"/static/ark.css", http.StatusOK, "--color-bg: #F5F2EB;"},
		{"/static/htmx.min.js", http.StatusOK, "htmx"},
	}

	for _, rt := range routes {
		t.Run(rt.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, rt.path, nil)
			req.RemoteAddr = "127.0.0.1:12345"
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			if w.Code != rt.expectedCode {
				t.Errorf("GET %s expected status %d, got %d", rt.path, rt.expectedCode, w.Code)
			}
			body := w.Body.String()
			if !strings.Contains(body, rt.contains) {
				t.Errorf("GET %s expected body to contain %q, got %q", rt.path, rt.contains, body)
			}
		})
	}
	if instApps, _ := server.fetchApps(); len(instApps) < 7 {
		t.Errorf("expected fresh DB to pre-install all 7 built-in apps, got %d", len(instApps))
	}
}

func TestAppLifecycleEndpoints(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-web-app-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	dbPath := filepath.Join(tmpDir, "test_ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`)
	if err != nil {
		t.Fatalf("failed to init schema: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	// 1. Install cyberchef
	form := url.Values{"id": {"cyberchef"}}
	req := httptest.NewRequest(http.MethodPost, "/api/apps/install", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusSeeOther {
		t.Fatalf("install expected redirect 303, got %d: %s", w.Code, w.Body.String())
	}

	var status string
	err = db.QueryRow("SELECT status FROM app_states WHERE id = 'cyberchef'").Scan(&status)
	if err != nil {
		t.Fatalf("failed to query app_states after install: %v", err)
	}
	if status != "stopped" {
		t.Errorf("expected installed app status 'stopped', got %s", status)
	}

	// 2. Start cyberchef -> status running, auto_start stays 0 (all containerized apps start stopped on next Ark boot)
	req = httptest.NewRequest(http.MethodPost, "/api/apps/start", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	var autoStart int
	_ = db.QueryRow("SELECT status, COALESCE(auto_start, 0) FROM app_states WHERE id = 'cyberchef'").Scan(&status, &autoStart)
	if status != "running" || autoStart != 0 {
		t.Errorf("expected app status 'running' and auto_start=0, got %s, %d", status, autoStart)
	}
	if ids := server.appsToRestore(); len(ids) != 0 {
		t.Errorf("expected appsToRestore to return empty (apps must start off on boot), got %v", ids)
	}

	// Simulate shutdown (runtime status becomes stopped, nothing restored on next startup)
	_, _ = db.Exec(`UPDATE app_states SET status = 'stopped', auto_start = 0 WHERE status = 'running'`)
	if ids := server.appsToRestore(); len(ids) != 0 {
		t.Errorf("expected no apps restored on next startup after shutdown, got %v", ids)
	}

	// 3. Stop cyberchef -> status stopped and auto_start = 0
	req = httptest.NewRequest(http.MethodPost, "/api/apps/stop", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	_ = db.QueryRow("SELECT status, COALESCE(auto_start, 0) FROM app_states WHERE id = 'cyberchef'").Scan(&status, &autoStart)
	if status != "stopped" || autoStart != 0 {
		t.Errorf("expected app status 'stopped' and auto_start=0, got %s, %d", status, autoStart)
	}
	if ids := server.appsToRestore(); len(ids) != 0 {
		t.Errorf("expected stopped app not to be restored on next startup, got %v", ids)
	}

	// 4. Uninstall cyberchef
	req = httptest.NewRequest(http.MethodPost, "/api/apps/uninstall", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	var count int
	_ = db.QueryRow("SELECT COUNT(*) FROM app_states WHERE id = 'cyberchef'").Scan(&count)
	if count != 0 {
		t.Errorf("expected app_states count 0 after uninstall, got %d", count)
	}
}

func TestCSSWCAGPalette(t *testing.T) {
	cssData, err := embeddedFiles.ReadFile("static/ark.css")
	if err != nil {
		t.Fatalf("failed to read embedded ark.css: %v", err)
	}
	css := string(cssData)

	expectedTokens := []string{
		"#F5F2EB", // Warm parchment background
		"#FDFBF7", // Elevated almanac surface
		"#1B2E26", // Forest-pine sidebar
		"#1C1F1D", // Archival ink text
		"#C25E28", // Terracotta primary accent
		"#525B54", // Muted sage secondary text
		"#D6CFC2", // Hairline parchment border
		"#2E6F40", // Forest success
		"#B91C1C", // Crimson error
		"--sidebar-width",
		"prefers-reduced-motion",
	}

	for _, token := range expectedTokens {
		if !strings.Contains(css, token) {
			t.Errorf("ark.css missing expected WCAG palette token: %s", token)
		}
	}
}

func TestJobQueueAndCancelEndpoints(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-web-jobs-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	dbPath := filepath.Join(tmpDir, "test_ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE jobs (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			target TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			progress REAL NOT NULL DEFAULT 0.0,
			progress_msg TEXT NOT NULL DEFAULT '',
			error_msg TEXT NOT NULL DEFAULT '',
			bytes_downloaded INTEGER NOT NULL DEFAULT 0,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			eta_seconds INTEGER NOT NULL DEFAULT 0,
			metadata TEXT NOT NULL DEFAULT '{}',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME
		);
	`)
	if err != nil {
		t.Fatalf("failed to init schema: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	jobStore := jobs.NewJobStore(db)
	qm := jobs.NewQueueManager(jobStore, jobs.DefaultQueueConfig())
	server.SetQueueManager(qm)

	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	// 1. Submit preset job via /api/jobs
	form := url.Values{"type": {"preset"}, "target": {"wikimed"}}
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect on job creation, got %d", w.Code)
	}

	var jobID, jobStatus string
	err = db.QueryRow("SELECT id, status FROM jobs LIMIT 1").Scan(&jobID, &jobStatus)
	if err != nil {
		t.Fatalf("failed to find inserted job: %v", err)
	}
	if jobStatus != "pending" {
		t.Errorf("expected initial status 'pending', got %q", jobStatus)
	}

	// 2. Verify System (/system) renders Cancel button for pending job and Home omits /jobs nav tab and Session Jobs
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	homeBody := w.Body.String()
	if strings.Contains(homeBody, `href="/jobs"`) {
		t.Errorf("expected /jobs link to be removed from navigation and Home card")
	}
	if strings.Contains(homeBody, "Session Jobs") {
		t.Errorf("expected Session Jobs to be moved off Home to /system")
	}

	req = httptest.NewRequest(http.MethodGet, "/system", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	sysBody := w.Body.String()
	if !strings.Contains(sysBody, "/api/jobs/cancel") {
		t.Errorf("expected /system page to render Cancel button for pending job")
	}

	// 3. Cancel job via /api/jobs/cancel
	cancelForm := url.Values{"id": {jobID}}
	req = httptest.NewRequest(http.MethodPost, "/api/jobs/cancel", strings.NewReader(cancelForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	_ = db.QueryRow("SELECT status FROM jobs WHERE id = ?", jobID).Scan(&jobStatus)
	if jobStatus != "cancelled" {
		t.Errorf("expected status 'cancelled' after cancel, got %q", jobStatus)
	}

	// 4. Retry job via /api/jobs/retry
	req = httptest.NewRequest(http.MethodPost, "/api/jobs/retry", strings.NewReader(cancelForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	_ = db.QueryRow("SELECT status FROM jobs WHERE id = ?", jobID).Scan(&jobStatus)
	if jobStatus != "pending" {
		t.Errorf("expected status 'pending' after retry, got %q", jobStatus)
	}

	// 5. Delete job via /api/jobs/delete
	req = httptest.NewRequest(http.MethodPost, "/api/jobs/delete", strings.NewReader(cancelForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	var count int
	_ = db.QueryRow("SELECT COUNT(*) FROM jobs WHERE id = ?", jobID).Scan(&count)
	if count != 0 {
		t.Errorf("expected job to be deleted, count = %d", count)
	}
}

func TestPhase2SettingsAndAIEndpoints(t *testing.T) {
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"llama3.2:3b"}]}`))
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"Boil Water\",\"answer\":\"Boil water for 1 minute.\",\"references\":[{\"id\":1,\"quote\":\"rolling boil for 1 minute\"}]}"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer aiSrv.Close()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test_ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	// 1. Save AI settings
	form := url.Values{
		"ai_server_url":  {aiSrv.URL},
		"ai_chat_model":  {"llama3.2:3b"},
		"ai_embed_model": {"nomic-embed-text"},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/ai", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from /settings/ai, got %d", w.Code)
	}

	// 2. Test AI connection endpoint
	req = httptest.NewRequest(http.MethodPost, "/api/ai/test", strings.NewReader(url.Values{"ai_server_url": {aiSrv.URL}}.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var testResp struct {
		OK     bool     `json:"ok"`
		Models []string `json:"models"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &testResp)
	if !testResp.OK || len(testResp.Models) != 1 || testResp.Models[0] != "llama3.2:3b" {
		t.Fatalf("unexpected /api/ai/test response: %s", w.Body.String())
	}

	// 3. Index a sample document synchronously (QueueManager nil in unit test)
	sampleDoc := filepath.Join(tmpDir, "water.txt")
	if err := os.WriteFile(sampleDoc, []byte("To purify water in emergencies, bring clear water to a rolling boil for 1 minute."), 0644); err != nil {
		t.Fatalf("write sample doc: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/ai/index", strings.NewReader(url.Values{"path": {sampleDoc}}.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from /api/ai/index, got %d (%s)", w.Code, w.Body.String())
	}

	// 4. Ask AI RAG chat endpoint should retrieve chunk citation and return LLM answer
	req = httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"question":"How long should I boil water?"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Boil water for 1 minute") || !strings.Contains(w.Body.String(), "water.txt") {
		t.Fatalf("unexpected /api/ai/chat response (%d): %s", w.Code, w.Body.String())
	}
}

func TestSettingsUSBAndUpdateRoutes(t *testing.T) {
	tmpDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmpDir, "zim"), 0755)
	_ = os.WriteFile(filepath.Join(tmpDir, "zim", "mini.zim"), []byte("zim-bytes"), 0644)

	dbPath := filepath.Join(tmpDir, "ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		CREATE TABLE jobs (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			target TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			progress REAL NOT NULL DEFAULT 0.0,
			progress_msg TEXT NOT NULL DEFAULT '',
			error_msg TEXT NOT NULL DEFAULT '',
			bytes_downloaded INTEGER NOT NULL DEFAULT 0,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			eta_seconds INTEGER NOT NULL DEFAULT 0,
			metadata TEXT NOT NULL DEFAULT '{}',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME
		);
		CREATE TABLE usb_profiles (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			description TEXT,
			config_json TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`)
	if err != nil {
		t.Fatalf("init schema: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	jobStore := jobs.NewJobStore(db)
	qm := jobs.NewQueueManager(jobStore, jobs.DefaultQueueConfig())
	server.SetQueueManager(qm)

	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Save a USB profile
	form := url.Values{
		"profile_name":   {"field_kit"},
		"categories":     {"zim"},
		"include_config": {"1"},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/usb-profile", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on /settings/usb-profile, got %d", w.Code)
	}

	// 2. Render /settings and verify Phase 3 USB + Updates cards and saved profile button appear
	req = httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "Start USB Export Job") || !strings.Contains(body, "field_kit") || !strings.Contains(body, "Updates &amp; Rollback") {
		t.Fatalf("expected Phase 3 Settings cards rendered, got status %d", w.Code)
	}

	// 3. Submit /settings/usb-export enqueues a usb job and redirects to /
	usbDest := filepath.Join(tmpDir, "usb-target")
	expForm := url.Values{
		"target_path": {"custom"},
		"custom_path": {usbDest},
		"categories":  {"zim"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/usb-export", strings.NewReader(expForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/system" {
		t.Fatalf("expected redirect to /system from /settings/usb-export, got %d -> %s", w.Code, w.Header().Get("Location"))
	}
	var jobType string
	if err := db.QueryRow(`SELECT type FROM jobs LIMIT 1`).Scan(&jobType); err != nil || jobType != jobs.TypeUSB {
		t.Fatalf("expected queued job type %q, got %q (err=%v)", jobs.TypeUSB, jobType, err)
	}

	// 4. Reject invalid/missing update bundle cleanly
	updForm := url.Values{"update_source": {filepath.Join(tmpDir, "nonexistent-update")}}
	req = httptest.NewRequest(http.MethodPost, "/settings/update", strings.NewReader(updForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Fatalf("expected redirect with err= for missing update bundle, got %d -> %s", w.Code, w.Header().Get("Location"))
	}
}

func TestHomeSessionJobsLimitAndGetContentArk(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "test_ark.db"))
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE jobs (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			target TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			progress REAL NOT NULL DEFAULT 0.0,
			progress_msg TEXT NOT NULL DEFAULT '',
			error_msg TEXT NOT NULL DEFAULT '',
			bytes_downloaded INTEGER NOT NULL DEFAULT 0,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			eta_seconds INTEGER NOT NULL DEFAULT 0,
			metadata TEXT NOT NULL DEFAULT '{}',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME
		);
	`)
	if err != nil {
		t.Fatalf("create jobs table: %v", err)
	}

	// Seed a job from a previous session (10 minutes ago) - must NOT appear on Home
	_, err = db.Exec(`
		INSERT INTO jobs (id, type, target, status, progress, progress_msg, created_at, updated_at)
		VALUES ('job-old', 'preset', 'old-session-target', 'done', 100.0, 'Done', datetime('now', '-10 minutes'), datetime('now', '-10 minutes'))
	`)
	if err != nil {
		t.Fatalf("insert old job: %v", err)
	}
	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	// Submit 6 active jobs in current session -> all 6 active jobs must appear on /system (unlimited active jobs)
	activeTargets := []string{"session-job-1", "session-job-2", "session-job-3", "session-job-4", "session-job-5", "session-job-6"}
	for _, tgt := range activeTargets {
		form := url.Values{"type": {"preset"}, "target": {tgt}}
		req := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(form.Encode()))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/system" {
			t.Fatalf("expected 303 redirect to /system, got %d -> %s", w.Code, w.Header().Get("Location"))
		}
	}

	// Insert 6 completed ('done') jobs in current session -> only the 5 most recent completed jobs may appear
	doneTargets := []string{"done-job-1", "done-job-2", "done-job-3", "done-job-4", "done-job-5", "done-job-6"}
	for i, tgt := range doneTargets {
		_, err := db.Exec(`
			INSERT INTO jobs (id, type, target, status, progress, progress_msg, created_at, updated_at, completed_at)
			VALUES (?, 'download', ?, 'done', 100.0, 'Complete', datetime('now', '+' || ? || ' seconds'), CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		`, tgt, tgt, i+1)
		if err != nil {
			t.Fatalf("insert done job %s: %v", tgt, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/system", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	if strings.Contains(body, "old-session-target") {
		t.Errorf("expected previous session completed job to be excluded from /system")
	}
	for _, act := range activeTargets {
		if !strings.Contains(body, act) {
			t.Errorf("expected /system to show all 6 active jobs, missing %q", act)
		}
	}
	if strings.Contains(body, "done-job-1") {
		t.Errorf("expected at most 5 completed jobs on /system, oldest completed job done-job-1 should be excluded")
	}
	for _, recentDone := range doneTargets[1:] {
		if !strings.Contains(body, recentDone) {
			t.Errorf("expected /system to include recent completed job %q", recentDone)
		}
	}

	// Verify /get-content includes all Ark options and Kiwix Library section
	req = httptest.NewRequest(http.MethodGet, "/get-content", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	gcBody := w.Body.String()
	for _, needle := range []string{
		"Quick Reference", "Popular Articles", "Complete Wikipedia (Compact)", "Complete Wikipedia (No Images)", "Complete Wikipedia (Full)",
		"Medicine", "Survival &amp; Preparedness", "Education &amp; Reference", "DIY &amp; Repair", "Agriculture &amp; Food", "Computing &amp; Technology",
		"Pacific Region", "Mountain Region", "West South Central", "East South Central", "South Atlantic",
		"West North Central", "East North Central", "Mid-Atlantic", "New England",
		"Kiwix Library Direct Access",
	} {
		if !strings.Contains(gcBody, needle) {
			t.Errorf("expected /get-content to render %q", needle)
		}
	}

	// Verify /api/kiwix/catalog parses OPDS feed cleanly
	opdsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <totalResults>1</totalResults>
  <entry>
    <id>urn:uuid:test-zim</id>
    <title>WikiMed English</title>
    <summary>Offline medical encyclopedia</summary>
    <language>eng</language>
    <category>medical</category>
    <flavour>maxi</flavour>
    <updated>2026-06-01T00:00:00Z</updated>
    <link rel="http://opds-spec.org/acquisition/open-access" type="application/x-zim" href="https://download.kiwix.org/zim/wikimed_en_all_maxi_2026-06.zim.meta4" length="1073741824"/>
  </entry>
</feed>`))
	}))
	defer opdsSrv.Close()
	t.Setenv("ARK_KIWIX_OPDS_URL", opdsSrv.URL)

	req = httptest.NewRequest(http.MethodGet, "/api/kiwix/catalog?q=wikimed", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/kiwix/catalog, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "WikiMed English") || !strings.Contains(w.Body.String(), "wikimed_en_all_maxi_2026-06.zim") {
		t.Errorf("unexpected /api/kiwix/catalog JSON: %s", w.Body.String())
	}

	// Verify disk library scan + safe delete
	zimDir := filepath.Join(tmpDir, "zim")
	_ = os.MkdirAll(zimDir, 0755)
	sampleZim := filepath.Join(zimDir, "wikipedia_en_mini_2026-06.zim")
	_ = os.WriteFile(sampleZim, []byte("zimbytes"), 0644)

	req = httptest.NewRequest(http.MethodGet, "/library", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "wikipedia_en_mini_2026-06.zim") {
		t.Errorf("expected /library to list on-disk .zim file")
	}

	// Reject path traversal delete outside ArkData
	delBad := url.Values{"rel_path": {"../outside.txt"}}
	req = httptest.NewRequest(http.MethodPost, "/api/library/delete", strings.NewReader(delBad.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Errorf("expected error redirect on traversal delete, got %s", w.Header().Get("Location"))
	}

	// Delete valid library ZIM
	delGood := url.Values{"rel_path": {"zim/wikipedia_en_mini_2026-06.zim"}}
	req = httptest.NewRequest(http.MethodPost, "/api/library/delete", strings.NewReader(delGood.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if _, err := os.Stat(sampleZim); !os.IsNotExist(err) {
		t.Errorf("expected deleted ZIM file to be removed from disk")
	}

	// Verify embedded catalog fallback works cleanly even outside repo root (standalone release binary)
	embeddedManifests, err := apps.LoadAllManifestsFS(catalog.FS)
	if err != nil || len(embeddedManifests) < 7 {
		t.Errorf("expected embedded catalog manifests to load cleanly, got count=%d err=%v", len(embeddedManifests), err)
	}
	origWD, _ := os.Getwd()
	_ = os.Chdir(t.TempDir())
	_, avail := server.fetchApps()
	_ = os.Chdir(origWD)
	if len(avail) < 7 {
		t.Errorf("expected fetchApps() to fall back to embedded catalog when disk catalog/ is absent, got %d apps", len(avail))
	}

	// Verify custom map pin save & read
	pinForm := url.Values{"title": {"Base Camp"}, "lat": {"45.5"}, "lng": {"-122.6"}, "category": {"shelter"}}
	req = httptest.NewRequest(http.MethodPost, "/api/maps/pins", strings.NewReader(pinForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	req = httptest.NewRequest(http.MethodGet, "/api/maps/pins", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "Base Camp") {
		t.Errorf("expected saved pin 'Base Camp' in /api/maps/pins JSON, got %s", w.Body.String())
	}

	// Verify custom Docker app save renders on Home (/) and /apps is removed (404)
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);`)
	customForm := url.Values{"name": {"My Wiki"}, "image": {"nginx:alpine"}, "port": {"80"}, "proxy_mode": {"path"}}
	req = httptest.NewRequest(http.MethodPost, "/api/apps/custom", strings.NewReader(customForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	homeOut := w.Body.String()
	if !strings.Contains(homeOut, "My Wiki") {
		t.Errorf("expected custom app on Home page")
	}
	if strings.Contains(homeOut, "Qdrant") || strings.Contains(homeOut, "qdrant/qdrant") {
		t.Errorf("expected qdrant app option to be removed")
	}
	for _, forbidden := range []string{`class="sidebar-footer"`, `<footer`, "Auto-updating every 2s", "Ark Archive:", "Session Jobs"} {
		if strings.Contains(homeOut, forbidden) {
			t.Errorf("expected Home UI not to contain %q", forbidden)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/system", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	sysOut := w.Body.String()
	if !strings.Contains(sysOut, "Ark Archive:") || !strings.Contains(sysOut, "Session Jobs") || !strings.Contains(sysOut, `action="/settings/shutdown"`) {
		t.Errorf("expected /system to host Storage (Ark Archive), Session Jobs, and Shut Down Ark controls")
	}

	// Verify /library card grid, origin icon endpoint, and AJAX Add to AI
	t.Setenv("ARK_OFFLINE_ICONS", "1")
	if err := os.MkdirAll(filepath.Join(tmpDir, "zim"), 0o755); err != nil {
		t.Fatalf("mkdir zim: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "zim", "wikipedia_en_top_mini.zim"), []byte("zim-stub"), 0o644); err != nil {
		t.Fatalf("write stub zim: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/library", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	libOut := w.Body.String()
	for _, want := range []string{`class="library-grid"`, `class="library-tile"`, `id="lib-context-menu"`, `/api/library/icon?`} {
		if !strings.Contains(libOut, want) {
			t.Errorf("expected /library grid UI to contain %q", want)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/api/library/icon?stem=wikipedia_en_top_mini&kind=zim", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "image/svg+xml") || !strings.Contains(w.Body.String(), "<svg") {
		t.Errorf("expected SVG fallback icon from /api/library/icon, got %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	server.queue = jobs.NewQueueManager(jobs.NewJobStore(db), jobs.QueueConfig{})
	aiForm := url.Values{"path": {"zim/wikipedia_en_top_mini.zim"}, "ajax": {"1"}}
	req = httptest.NewRequest(http.MethodPost, "/api/ai/index", strings.NewReader(aiForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("expected JSON ok:true from /api/ai/index ajax=1, got %d: %s", w.Code, w.Body.String())
	}
	var idxResp struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &idxResp)
	if idxResp.JobID == "" {
		t.Fatalf("expected job_id from /api/ai/index ajax=1")
	}
	req = httptest.NewRequest(http.MethodGet, "/api/jobs/status?id="+url.QueryEscape(idxResp.JobID), nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"pending"`) {
		t.Errorf("expected pending job JSON from /api/jobs/status, got %d: %s", w.Code, w.Body.String())
	}

	// Verify /ask includes vendored Markdown + KaTeX offline assets
	req = httptest.NewRequest(http.MethodGet, "/ask", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askOut := w.Body.String()
	for _, want := range []string{"/static/vendor/katex.min.css", "/static/vendor/marked.min.js", "/static/vendor/katex.min.js", "renderMarkdownAndMath"} {
		if !strings.Contains(askOut, want) {
			t.Errorf("expected /ask to include %q", want)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/static/vendor/katex.min.js", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.Len() < 1000 {
		t.Errorf("expected /static/vendor/katex.min.js served offline, got %d len=%d", w.Code, w.Body.Len())
	}

	req = httptest.NewRequest(http.MethodGet, "/get-content", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	gcOut := w.Body.String()
	for _, want := range []string{"<li>Medical Library</li>", "<li>NHS Medicines</li>", "data-tier-tags=", "data-tier-installed="} {
		if !strings.Contains(gcOut, want) {
			t.Errorf("expected /get-content reactive 1-2 word bullet item %q", want)
		}
	}

	// Verify GitHub commit check endpoint with mock API
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"sha":"9999999999999999999999999999999999999999","commit":{"message":"New commit","author":{"name":"dev","date":"2026-12-28T00:00:00Z"}}}`))
	}))
	defer ghSrv.Close()
	t.Setenv("ARK_GITHUB_API_URL", ghSrv.URL)
	req = httptest.NewRequest(http.MethodGet, "/api/update/check?repo=soap353/ARK", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"has_update":true`) {
		t.Errorf("expected has_update:true from /api/update/check, got %d: %s", w.Code, w.Body.String())
	}
}

func TestBuiltInNativeZIMReaderWithoutKiwixContainer(t *testing.T) {
	tmpDir := t.TempDir()
	zimDir := filepath.Join(tmpDir, "zim")
	if err := os.MkdirAll(zimDir, 0o755); err != nil {
		t.Fatalf("mkdir zim: %v", err)
	}

	// Build a minimal valid ZIM v6 (Zstd-compressed) archive with 2 HTML articles and mainPage=0
	article1 := []byte("<html><head><title>Penicillin</title></head><body><h1>Penicillin</h1><p>Beta-lactam antibiotic.</p></body></html>")
	article2 := []byte("<html><head><title>Solar Cell</title></head><body><h1>Solar Cell</h1><p>Photovoltaic diode.</p></body></html>")

	var blobData bytes.Buffer
	tableSize := uint32(3 * 4)
	offs := []uint32{tableSize, tableSize + uint32(len(article1)), tableSize + uint32(len(article1)+len(article2))}
	blobData.Write(article1)
	blobData.Write(article2)

	var uncompressed bytes.Buffer
	for _, off := range offs {
		_ = binary.Write(&uncompressed, binary.LittleEndian, off)
	}
	uncompressed.Write(blobData.Bytes())

	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	var clusterBuf bytes.Buffer
	clusterBuf.WriteByte(5)
	clusterBuf.Write(enc.EncodeAll(uncompressed.Bytes(), nil))

	mimeList := []byte("text/html;raw=true\x00\x00")
	mimePos := uint64(80)
	dirStart := mimePos + uint64(len(mimeList))
	var dirBuf bytes.Buffer
	entries := []struct{ url, title string }{
		{"Main_Page", "Penicillin Main"},
		{"Solar_Cell", "Solar Cell"},
	}
	entryOffs := make([]uint64, len(entries))
	for i, e := range entries {
		entryOffs[i] = dirStart + uint64(dirBuf.Len())
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0))
		dirBuf.WriteByte(0)
		dirBuf.WriteByte('C')
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
		_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(i))
		dirBuf.WriteString(e.url + "\x00")
		dirBuf.WriteString(e.title + "\x00")
	}
	urlPtrPos := dirStart + uint64(dirBuf.Len())
	clusterPtrPos := urlPtrPos + uint64(len(entries)*8)
	clusterDataPos := clusterPtrPos + 8

	var zimBuf bytes.Buffer
	var hdr [80]byte
	binary.LittleEndian.PutUint32(hdr[0:4], ai.ZIMMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], 6)
	binary.LittleEndian.PutUint16(hdr[6:8], 3)
	binary.LittleEndian.PutUint32(hdr[24:28], 2)
	binary.LittleEndian.PutUint32(hdr[28:32], 1)
	binary.LittleEndian.PutUint64(hdr[32:40], urlPtrPos)
	binary.LittleEndian.PutUint64(hdr[40:48], urlPtrPos)
	binary.LittleEndian.PutUint64(hdr[48:56], clusterPtrPos)
	binary.LittleEndian.PutUint64(hdr[56:64], mimePos)
	binary.LittleEndian.PutUint32(hdr[64:68], 0) // MainPage = 0
	binary.LittleEndian.PutUint64(hdr[72:80], clusterDataPos+uint64(clusterBuf.Len()))
	zimBuf.Write(hdr[:])
	zimBuf.Write(mimeList)
	zimBuf.Write(dirBuf.Bytes())
	for _, off := range entryOffs {
		_ = binary.Write(&zimBuf, binary.LittleEndian, off)
	}
	_ = binary.Write(&zimBuf, binary.LittleEndian, clusterDataPos)
	zimBuf.Write(clusterBuf.Bytes())

	if err := os.WriteFile(filepath.Join(zimDir, "mini_wiki.zim"), zimBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write zim: %v", err)
	}

	server, err := NewServer(nil, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	// 1. /library opens local ZIMs via /read/zim/<stem>/ in a new tab instead of /a/kiwix/
	req := httptest.NewRequest(http.MethodGet, "/library", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	libBody := w.Body.String()
	if !strings.Contains(libBody, `href="/read/zim/mini_wiki/"`) || !strings.Contains(libBody, `target="_blank"`) {
		t.Errorf("expected /library ZIM card to link to /read/zim/mini_wiki/ with target=\"_blank\"")
	}
	if !strings.Contains(libBody, `action="/read/zim/mini_wiki/"`) {
		t.Errorf("expected /library ZIM card to include inline book search form")
	}

	// Verify GET /read/zim/mini_wiki/?q=penicillin and streaming v6.3 fallback scanTitlesStreaming both return hits
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/?q=penicillin", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Penicillin") {
		t.Errorf("expected /read/zim/mini_wiki/?q=penicillin to render matching Penicillin result, got %d", w.Code)
	}
	if arc, aerr := getZIMArchive(filepath.Join(tmpDir, "zim", "mini_wiki.zim"), "mini_wiki"); aerr != nil {
		t.Fatalf("getZIMArchive: %v", aerr)
	} else if hits := arc.scanTitlesStreaming("penicillin", []string{"penicillin"}, 10); len(hits) == 0 || !strings.Contains(hits[0].title, "Penicillin") {
		t.Errorf("expected scanTitlesStreaming to find Penicillin, got %+v", hits)
	}

	// 2. /a/kiwix/ redirects cleanly to /library
	req = httptest.NewRequest(http.MethodGet, "/a/kiwix/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/library" {
		t.Errorf("expected /a/kiwix/ to redirect 303 -> /library, got %d -> %s", w.Code, w.Header().Get("Location"))
	}

	// 3. /read/zim/mini_wiki/ opens the ZIM archive's built-in front page directly (302 -> /read/zim/mini_wiki/C/Main_Page)
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/read/zim/mini_wiki/C/Main_Page" {
		t.Fatalf("expected /read/zim/mini_wiki/ to redirect 302 -> /read/zim/mini_wiki/C/Main_Page, got %d -> %s", w.Code, w.Header().Get("Location"))
	}

	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/__main__", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/read/zim/mini_wiki/C/Main_Page" {
		t.Fatalf("expected 302 -> /read/zim/mini_wiki/C/Main_Page, got %d -> %s", w.Code, w.Header().Get("Location"))
	}

	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Main_Page", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	pageOut := w.Body.String()
	for _, want := range []string{"Beta-lactam antibiotic.", `id="ark-proxy-nav"`, `id="ark-download-btn"`, `id="ark-download-pdf"`, `id="ark-download-html"`, `id="ark-page-pager"`, `id="ark-prev-page"`, `id="ark-next-page"`, `id="ark-current-page-label"`, `/read/zim/mini_wiki/C/Solar_Cell`, `id="ark-theme-sel"`, `highlightAIQuote`, `+ Add to AI`} {
		if w.Code != http.StatusOK || !strings.Contains(pageOut, want) {
			if want == `id="ark-prev-page"` {
				continue // Main_Page may be first in sequence
			}
			t.Errorf("expected rendered ZIM article to contain %q, got %d", want, w.Code)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Solar_Cell", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="ark-prev-page"`) || !strings.Contains(w.Body.String(), `/read/zim/mini_wiki/C/Main_Page`) {
		t.Errorf("expected Solar_Cell bottom pager to link back to Main_Page, got %d", w.Code)
	}

	// 4. In-ZIM title search (/read/zim/mini_wiki/?q=solar) finds Solar Cell
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/?q=solar", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/read/zim/mini_wiki/C/Solar_Cell") {
		t.Errorf("expected ZIM title search result linking to Solar_Cell, got %d: %s", w.Code, w.Body.String())
	}

	// 5. ?download=1 returns standalone HTML attachment without reader chrome
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Main_Page?download=1", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	disp := w.Header().Get("Content-Disposition")
	if w.Code != http.StatusOK || !strings.Contains(disp, "attachment;") || !strings.Contains(disp, ".html") {
		t.Errorf("expected HTML attachment response, got %d disp=%q", w.Code, disp)
	}
	if !strings.Contains(w.Body.String(), "Beta-lactam antibiotic.") || strings.Contains(w.Body.String(), `id="ark-proxy-nav"`) {
		t.Errorf("expected clean standalone HTML without reader nav")
	}

	// 6. Media/video HTTP Range requests (206 Partial Content) for scrubbing
	vidDir := filepath.Join(tmpDir, "media", "video")
	_ = os.MkdirAll(vidDir, 0o755)
	_ = os.WriteFile(filepath.Join(vidDir, "clip.mp4"), []byte("0123456789ABCDEF"), 0o644)
	req = httptest.NewRequest(http.MethodGet, "/media/video/clip.mp4", nil)
	req.Header.Set("Range", "bytes=4-7")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusPartialContent || w.Body.String() != "4567" {
		t.Errorf("expected 206 Partial Content '4567' for video Range request, got %d (%q)", w.Code, w.Body.String())
	}

	// 7. Reader theme persists in SQLite across pages and restarts via /api/reader/theme
	themeDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer themeDB.Close()
	_, _ = themeDB.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	serverWithDB, err := NewServer(themeDB, tmpDir)
	if err != nil {
		t.Fatalf("NewServer with db: %v", err)
	}
	muxWithDB := http.NewServeMux()
	if err := serverWithDB.RegisterRoutes(muxWithDB); err != nil {
		t.Fatalf("RegisterRoutes with db: %v", err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/reader/theme", strings.NewReader(`{"theme":"sepia"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	muxWithDB.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"theme":"sepia"`) {
		t.Fatalf("expected /api/reader/theme POST to save sepia, got %d: %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Main_Page", nil)
	w = httptest.NewRecorder()
	muxWithDB.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `var SERVER_THEME = "sepia";`) {
		t.Errorf("expected ZIM page to embed saved SERVER_THEME sepia, got %d", w.Code)
	}
}

func TestAskAttachmentsInlineLinksAndIndexedZIMToolbar(t *testing.T) {
	tmpDir := t.TempDir()
	zimDir := filepath.Join(tmpDir, "zim")
	if err := os.MkdirAll(zimDir, 0o755); err != nil {
		t.Fatalf("mkdir zim: %v", err)
	}
	zimPath := filepath.Join(zimDir, "mini_wiki.zim")

	// Minimal valid ZIM v6 (Zstd) with Albert Einstein article
	article := []byte("<html><head><title>Albert Einstein</title></head><body><p>His mass-energy equivalence formula E = mc^2 was published in 1905 during his miracle year.</p></body></html>")
	tableSize := uint32(2 * 4)
	offs := []uint32{tableSize, tableSize + uint32(len(article))}
	var uncompressed bytes.Buffer
	for _, off := range offs {
		_ = binary.Write(&uncompressed, binary.LittleEndian, off)
	}
	uncompressed.Write(article)
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	var clusterBuf bytes.Buffer
	clusterBuf.WriteByte(5)
	clusterBuf.Write(enc.EncodeAll(uncompressed.Bytes(), nil))

	mimeList := []byte("text/html;raw=true\x00\x00")
	mimePos := uint64(80)
	dirStart := mimePos + uint64(len(mimeList))
	var dirBuf bytes.Buffer
	entryOff := dirStart
	_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0))
	dirBuf.WriteByte(0)
	dirBuf.WriteByte('C')
	_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
	dirBuf.WriteString("Albert_Einstein\x00Albert Einstein\x00")
	urlPtrPos := dirStart + uint64(dirBuf.Len())
	clusterPtrPos := urlPtrPos + 8
	clusterDataPos := clusterPtrPos + 8
	var hdr [80]byte
	binary.LittleEndian.PutUint32(hdr[0:4], ai.ZIMMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], 6)
	binary.LittleEndian.PutUint16(hdr[6:8], 3)
	binary.LittleEndian.PutUint32(hdr[24:28], 1)
	binary.LittleEndian.PutUint32(hdr[28:32], 1)
	binary.LittleEndian.PutUint64(hdr[32:40], urlPtrPos)
	binary.LittleEndian.PutUint64(hdr[40:48], urlPtrPos)
	binary.LittleEndian.PutUint64(hdr[48:56], clusterPtrPos)
	binary.LittleEndian.PutUint64(hdr[56:64], mimePos)
	binary.LittleEndian.PutUint32(hdr[64:68], 0)
	binary.LittleEndian.PutUint64(hdr[72:80], clusterDataPos+uint64(clusterBuf.Len()))
	var zimBuf bytes.Buffer
	zimBuf.Write(hdr[:])
	zimBuf.Write(mimeList)
	zimBuf.Write(dirBuf.Bytes())
	_ = binary.Write(&zimBuf, binary.LittleEndian, entryOff)
	_ = binary.Write(&zimBuf, binary.LittleEndian, clusterDataPos)
	zimBuf.Write(clusterBuf.Bytes())
	if err := os.WriteFile(zimPath, zimBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write zim: %v", err)
	}

	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "ark.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)

	var capturedPrompt string
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		s := body.String()
		if !strings.Contains(s, "summarizing strictly the user's query below") {
			capturedPrompt = s
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"Mass Energy Equivalence Note\",\"answer\":\"Einstein derived $E = mc^2$.\",\"references\":[{\"id\":1,\"quote\":\"mass-energy equivalence formula\"}]}"}}]}`))
	}))
	defer aiSrv.Close()

	_, _ = db.Exec(`INSERT INTO settings (key, value) VALUES ('ai_server_url', ?), ('ai_chat_model', 'test-vision')`, aiSrv.URL)

	ctx := t.Context()
	if _, err := ai.IndexSource(ctx, db, ai.Conn{}, "zim", zimPath, "", nil); err != nil {
		t.Fatalf("IndexSource zim: %v", err)
	}

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Indexed ZIM archive must NOT render '+ Add to AI' button on individual article pages
	req := httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Albert_Einstein", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "+ Add to AI") {
		t.Errorf("expected + Add to AI button to be suppressed for already-indexed ZIM archive, got %d", w.Code)
	}

	// 2. Ask UI renders large chat window + attach button + compact classes
	req = httptest.NewRequest(http.MethodGet, "/ask", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askHTML := w.Body.String()
	for _, want := range []string{`id="ask-attach-btn"`, `id="ask-files"`, `user-msg-compact`, `ai-msg-open`, `ai-chat-card`} {
		if !strings.Contains(askHTML, want) {
			t.Errorf("expected /ask HTML to contain %q", want)
		}
	}

	// 3. Multipart upload with temporary text + image attachment sends both to AI without storing in rag_documents
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("question", "Explain mass-energy equivalence using the attached note")
	fw1, _ := mw.CreateFormFile("files", "note.txt")
	_, _ = fw1.Write([]byte("Temporary solar note snippet"))
	fw2, _ := mw.CreateFormFile("files", "diagram.png")
	_, _ = fw2.Write([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	_ = mw.Close()

	req = httptest.NewRequest(http.MethodPost, "/api/ai/chat", &mpBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 from multipart /api/ai/chat, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(capturedPrompt, "Temporary solar note snippet") || !strings.Contains(capturedPrompt, "data:image/png;base64,") {
		t.Errorf("expected prompt to include temporary text & base64 image, got %s", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "[1] Title: Albert Einstein") {
		t.Errorf("expected RAG prompt to provide numbered context source [1], got %s", capturedPrompt)
	}
	if !strings.Contains(w.Body.String(), "/read/zim/mini_wiki/C/Albert_Einstein?ark_hl=") {
		t.Errorf("expected /api/ai/chat JSON response to return verified ZIM ?ark_hl= citation link, got %s", w.Body.String())
	}
	var ragCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM rag_documents`).Scan(&ragCount)
	if ragCount != 1 {
		t.Errorf("expected temporary uploads NOT to persist into rag_documents (count=%d)", ragCount)
	}

	// 4. Space-containing ZIM URL resolves to underscore entry cleanly
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Albert%20Einstein", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "mass-energy equivalence formula") {
		t.Errorf("expected space-to-underscore ZIM resolution, got %d", w.Code)
	}

	// 5. parseStructuredAIResponse parses AI JSON with LaTeX backslashes, strips inline links from answer, and maps numbered references
	rawJSON := "```json\n{\n  \"title\": \"Mass Energy Equivalence Query\",\n  \"answer\": \"Einstein derived $\\frac{E}{c^2} = m$ and $\\theta + \\nabla \\cdot \\mathbf{E}$ without [inline link](https://en.wikipedia.org/wiki/Test).\",\n  \"references\": [{\"id\": 1, \"quote\": \"mass-energy equivalence formula E = mc^2 was published in 1905\"}]\n}\n```"
	cleanAns, parsedTitle, refs := server.parseStructuredAIResponse(rawJSON, "Explain mass-energy equivalence", []chatCitation{{
		Num:        1,
		Title:      "Albert Einstein (mini_wiki)",
		CleanTitle: "Albert Einstein",
		Path:       zimPath + "#Albert_Einstein",
		URL:        "/read/zim/mini_wiki/C/Albert_Einstein?ark_hl=formula%20was%20published",
		Snippet:    "formula was published",
	}})
	if parsedTitle != "Mass Energy Equivalence Query" {
		t.Errorf("unexpected parsedTitle: %q", parsedTitle)
	}
	if strings.Contains(cleanAns, "https://") || strings.Contains(cleanAns, "[inline link]") ||
		!strings.Contains(cleanAns, `\frac{E}{c^2}`) || !strings.Contains(cleanAns, `\theta`) || !strings.Contains(cleanAns, `\nabla`) {
		t.Errorf("expected cleanAns to preserve LaTeX and strip inline links, got %q", cleanAns)
	}
	if len(refs) != 1 || refs[0].Num != 1 || !strings.Contains(refs[0].URL, "/read/zim/mini_wiki/C/Albert_Einstein?ark_hl=") {
		t.Errorf("expected 1 numbered reference with verified ZIM URL, got %+v", refs)
	}

	// When AI returns references: [], no citations should be attached even if candidates were retrieved
	emptyRefJSON := `{"title":"General Greeting","answer":"Hello! How can I help?","references":[]}`
	_, _, noRefs := server.parseStructuredAIResponse(emptyRefJSON, "Hello", []chatCitation{{
		Num:        1,
		Title:      "Albert Einstein (mini_wiki)",
		CleanTitle: "Albert Einstein",
		Path:       zimPath + "#Albert_Einstein",
		URL:        "/read/zim/mini_wiki/C/Albert_Einstein",
	}})
	if len(noRefs) != 0 {
		t.Errorf("expected 0 citations when AI returns empty references, got %+v", noRefs)
	}

	// 6. /apps subpage is completely removed (404)
	req = httptest.NewRequest(http.MethodGet, "/apps", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected /apps to return 404, got %d", w.Code)
	}

	// 7. Ask UI session controls & full session persistence lifecycle
	for _, want := range []string{`id="ask-session-select"`, `id="ask-pin-btn"`, `id="ask-del-btn"`} {
		if !strings.Contains(askHTML, want) {
			t.Errorf("expected /ask HTML to include %q", want)
		}
	}

	// Create session via /api/ai/chat
	req = httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"question":"What is Einstein formula?"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	var chatOut struct {
		SessionID     string `json:"session_id"`
		SessionTitle  string `json:"session_title"`
		SessionPinned bool   `json:"session_pinned"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &chatOut)
	if chatOut.SessionID == "" || chatOut.SessionTitle == "" || len(strings.Fields(chatOut.SessionTitle)) > 4 || chatOut.SessionPinned {
		t.Fatalf("unexpected session metadata from /api/ai/chat: %+v", chatOut)
	}

	// Pin session permanently
	pinForm := url.Values{"id": {chatOut.SessionID}, "pinned": {"1"}}
	req = httptest.NewRequest(http.MethodPost, "/api/ai/sessions/pin", strings.NewReader(pinForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pinned":true`) {
		t.Fatalf("expected pinned:true, got %d: %s", w.Code, w.Body.String())
	}

	// Fetch session history & list sessions
	req = httptest.NewRequest(http.MethodGet, "/api/ai/sessions/get?id="+url.QueryEscape(chatOut.SessionID), nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "What is Einstein formula?") {
		t.Errorf("expected saved session history messages, got %d: %s", w.Code, w.Body.String())
	}

	// Delete session
	delForm := url.Values{"id": {chatOut.SessionID}}
	req = httptest.NewRequest(http.MethodPost, "/api/ai/sessions/delete", strings.NewReader(delForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("expected delete session ok:true, got %d: %s", w.Code, w.Body.String())
	}

	// 8. Verify Home right-click start/stop/port menu and no Remove button on completed jobs
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS app_states (id TEXT PRIMARY KEY, name TEXT NOT NULL, category TEXT NOT NULL, image TEXT NOT NULL DEFAULT '', container_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'stopped', port INTEGER NOT NULL DEFAULT 0, proxy_mode TEXT NOT NULL DEFAULT 'path', auto_start INTEGER NOT NULL DEFAULT 0, created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP)`)
	instForm := url.Values{"id": {"convertx"}}
	req = httptest.NewRequest(http.MethodPost, "/api/apps/install", strings.NewReader(instForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `id="home-app-menu"`) || !strings.Contains(w.Body.String(), `id="app-ctx-start"`) || !strings.Contains(w.Body.String(), `id="app-ctx-stop"`) {
		t.Errorf("expected Home UI to include right-click start/stop app context menu")
	}
}

func TestOfflineMapsViewerAndPMTiles(t *testing.T) {
	tmpDir := t.TempDir()
	mapsDir := filepath.Join(tmpDir, "maps")
	if err := os.MkdirAll(mapsDir, 0o755); err != nil {
		t.Fatalf("mkdir maps: %v", err)
	}

	// Build a minimal valid PMTiles v3 file (127-byte header + raw JSON metadata)
	metaJSON := []byte(`{"name":"Test Region","vector_layers":[{"id":"roads"}]}`)
	buf := make([]byte, pmtilesHeaderLen+len(metaJSON)+16)
	copy(buf[0:7], "PMTiles")
	buf[7] = 3
	binary.LittleEndian.PutUint64(buf[24:32], uint64(pmtilesHeaderLen))
	binary.LittleEndian.PutUint64(buf[32:40], uint64(len(metaJSON)))
	buf[97] = 1 // no internal compression
	buf[99] = 1 // MVT
	buf[100] = 0 // minzoom
	buf[101] = 14
	putI32 := func(off int, v int32) {
		binary.LittleEndian.PutUint32(buf[off:off+4], uint32(v))
	}
	putI32(102, -755000000) // -75.5
	putI32(106, 388000000)  // 38.8
	putI32(110, -739000000) // -73.9
	putI32(114, 413000000)  // 41.3
	buf[118] = 6
	putI32(119, -747000000)
	putI32(123, 400500000)
	copy(buf[pmtilesHeaderLen:], metaJSON)

	pmPath := filepath.Join(mapsDir, "test_nj.pmtiles")
	if err := os.WriteFile(pmPath, buf, 0o644); err != nil {
		t.Fatalf("write pmtiles: %v", err)
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Native header parsing
	meta, err := ParsePMTilesMeta(pmPath)
	if err != nil {
		t.Fatalf("ParsePMTilesMeta: %v", err)
	}
	if meta.MaxZoom != 14 || meta.TileType != "mvt" || meta.Name != "Test Region" {
		t.Errorf("unexpected parsed pmtiles meta: %+v", meta)
	}

	// 2. Range request to /maps/files/test_nj.pmtiles returns 206 Partial Content
	req := httptest.NewRequest(http.MethodGet, "/maps/files/test_nj.pmtiles", nil)
	req.Header.Set("Range", "bytes=0-6")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusPartialContent || w.Body.String() != "PMTiles" {
		t.Errorf("expected 206 Partial Content 'PMTiles', got %d (%q)", w.Code, w.Body.String())
	}

	// Traversal guard
	req = httptest.NewRequest(http.MethodGet, "/maps/files/..%2Fsecret.pmtiles", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 on path traversal, got %d", w.Code)
	}

	// 3. Native TileJSON endpoint works without container
	req = httptest.NewRequest(http.MethodGet, "/api/maps/tilejson?name=test_nj", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"maxzoom":14`) || !strings.Contains(w.Body.String(), `/maps/files/test_nj.pmtiles`) {
		t.Errorf("expected valid TileJSON from /api/maps/tilejson, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Interactive /maps page includes unified MapLibre + /maps/tiles/ source without redundant page header
	req = httptest.NewRequest(http.MethodGet, "/maps?place=test_nj", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{"maplibre-gl.js", "basemaps.js", "/maps/tiles/{z}/{x}/{y}.mvt", "test_nj.pmtiles", `id="extract-maps-details"`, "Download Maps", "ark-popup-delete-btn", "ark_maps_prefs", "saveCurrentViewport"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /maps HTML to contain %q", want)
		}
	}
	if idxLocal, idxMarkers := strings.Index(body, "window.ARK_IS_LOCAL"), strings.Index(body, "renderMapMarkers()"); idxLocal < 0 || idxMarkers < 0 || idxLocal > idxMarkers {
		t.Errorf("expected window.ARK_IS_LOCAL (%d) to be defined before renderMapMarkers() (%d)", idxLocal, idxMarkers)
	}
	for _, unwanted := range []string{"Installed Map Regions", `id="map-places-bar"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("expected /maps HTML not to contain %q", unwanted)
		}
	}

	// 4b. Verify Hilbert zxyToTileID and unified tile endpoint handle missing tiles cleanly with 204
	if zxyToTileID(0, 0, 0) != 0 || zxyToTileID(1, 0, 0) != 1 || zxyToTileID(1, 1, 0) != 4 {
		t.Errorf("unexpected zxyToTileID Hilbert values")
	}
	req = httptest.NewRequest(http.MethodGet, "/maps/tiles/0/0/0.mvt", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 No Content when synthetic archive has empty root dir, got %d", w.Code)
	}

	// 5. Missing font PBF fallback returns 200 empty protobuf instead of 404
	req = httptest.NewRequest(http.MethodGet, "/static/vendor/maps/fonts/Noto%20Sans%20Regular/12800-13055.pbf", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-protobuf" {
		t.Errorf("expected 200 application/x-protobuf for missing font range, got %d (%q)", w.Code, w.Header().Get("Content-Type"))
	}

	// 6. Library does NOT include .pmtiles map files in the library items grid
	req = httptest.NewRequest(http.MethodGet, "/library", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "test_nj.pmtiles") || strings.Contains(w.Body.String(), "/maps?place=test_nj") {
		t.Errorf("expected /library not to include .pmtiles map files, got %d", w.Code)
	}

	// 7. Pins API supports JSON mode without HTML redirect
	pinForm := url.Values{"title": {"Trailhead"}, "lat": {"40.1"}, "lng": {"-74.5"}, "category": {"waypoint"}, "format": {"json"}}
	req = httptest.NewRequest(http.MethodPost, "/api/maps/pins", strings.NewReader(pinForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Trailhead"`) {
		t.Errorf("expected 200 JSON pin response, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAskAIFederatedFeaturesAndStreaming(t *testing.T) {
	// Reset auto-index cooldown so this test runs syncAutoIndexedDirs deterministically
	autoIdxMu.Lock()
	autoIdxLast = time.Time{}
	autoIdxMu.Unlock()

	// Mock Ollama + OpenAI server reporting /api/ps context_length=16384 and streaming JSON answer
	aiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"test-llm","model":"test-llm","context_length":16384}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			b1, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": `{"title":"Burn First Aid","answer":"Cool burn gently`}}}})
			b2, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": ` and cover.","references":[{"id":1,"quote":"Aloe"}],"map_actions":[{"title":"Clinic","lat":40.1,"lng":-74.5}]}`}}}})
			_, _ = w.Write([]byte("data: " + string(b1) + "\n\ndata: " + string(b2) + "\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer aiSrv.Close()

	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`INSERT INTO settings (key, value) VALUES ('ai_server_url', ?), ('ai_chat_model', 'test-llm')`, aiSrv.URL)

	// Create sample note (#4), sample ZIM (#1, #5, #6), and sample druglabels.db (#3)
	notesDir := filepath.Join(tmpDir, "notes")
	_ = os.MkdirAll(notesDir, 0o755)
	_ = os.WriteFile(filepath.Join(notesDir, "camp_checklist.md"), []byte("# Camp Water\nCarry two Sawyer squeeze filters and backup Aquamira drops."), 0o644)

	dlDir := filepath.Join(tmpDir, "druglabels")
	_ = os.MkdirAll(dlDir, 0o755)
	dlDB, err := sql.Open("sqlite", filepath.Join(dlDir, "druglabels.db"))
	if err != nil {
		t.Fatalf("open druglabels: %v", err)
	}
	_, _ = dlDB.Exec(`
		CREATE TABLE labels (set_id TEXT PRIMARY KEY, brand_name TEXT, generic_name TEXT, manufacturer TEXT, ndc TEXT, imprint TEXT, boxed_warning TEXT, indications TEXT, dosage TEXT, warnings TEXT);
		CREATE VIRTUAL TABLE labels_fts USING fts5(set_id UNINDEXED, brand_name, generic_name, ndc, imprint, indications, warnings, content='labels', content_rowid='rowid');
		INSERT INTO labels (set_id, brand_name, generic_name, manufacturer, ndc, imprint, boxed_warning, indications, dosage, warnings)
		VALUES ('set-1', 'Advil', 'Ibuprofen', 'Haleon', '0573-0164', 'I-2', '', 'Pain reliever and fever reducer.', '200 mg every 4 to 6 hours', 'Stomach bleeding warning.');
		INSERT INTO labels_fts(labels_fts) VALUES('rebuild');
	`)
	_ = dlDB.Close()

	zimDir := filepath.Join(tmpDir, "zim")
	_ = os.MkdirAll(zimDir, 0o755)
	zimPath := filepath.Join(zimDir, "mini_wiki.zim")
	{
		art := []byte("<html><head><title>Einstein</title></head><body><h1>Einstein</h1><p>Speed of light in vacuum is 299792458 m/s.</p></body></html>")
		var unc bytes.Buffer
		_ = binary.Write(&unc, binary.LittleEndian, uint32(8))
		_ = binary.Write(&unc, binary.LittleEndian, uint32(8+len(art)))
		unc.Write(art)
		enc, _ := zstd.NewWriter(nil)
		var cb bytes.Buffer
		cb.WriteByte(5)
		cb.Write(enc.EncodeAll(unc.Bytes(), nil))
		_ = enc.Close()

		mimeList := []byte("text/html;raw=true\x00\x00")
		mimePos := uint64(80)
		dirStart := mimePos + uint64(len(mimeList))
		var dir bytes.Buffer
		_ = binary.Write(&dir, binary.LittleEndian, uint16(0))
		dir.WriteByte(0)
		dir.WriteByte('C')
		_ = binary.Write(&dir, binary.LittleEndian, uint32(0))
		_ = binary.Write(&dir, binary.LittleEndian, uint32(0))
		_ = binary.Write(&dir, binary.LittleEndian, uint32(0))
		dir.WriteString("Main_Page\x00Einstein\x00")
		urlPtrPos := dirStart + uint64(dir.Len())
		clusterPtrPos := urlPtrPos + 8
		clusterDataPos := clusterPtrPos + 8
		var zb bytes.Buffer
		var hdr [80]byte
		binary.LittleEndian.PutUint32(hdr[0:4], ai.ZIMMagic)
		binary.LittleEndian.PutUint16(hdr[4:6], 6)
		binary.LittleEndian.PutUint16(hdr[6:8], 3)
		binary.LittleEndian.PutUint32(hdr[24:28], 1)
		binary.LittleEndian.PutUint32(hdr[28:32], 1)
		binary.LittleEndian.PutUint64(hdr[32:40], urlPtrPos)
		binary.LittleEndian.PutUint64(hdr[40:48], urlPtrPos)
		binary.LittleEndian.PutUint64(hdr[48:56], clusterPtrPos)
		binary.LittleEndian.PutUint64(hdr[56:64], mimePos)
		binary.LittleEndian.PutUint32(hdr[64:68], 0)
		binary.LittleEndian.PutUint64(hdr[72:80], clusterDataPos+uint64(cb.Len()))
		zb.Write(hdr[:])
		zb.Write(mimeList)
		zb.Write(dir.Bytes())
		_ = binary.Write(&zb, binary.LittleEndian, dirStart)
		_ = binary.Write(&zb, binary.LittleEndian, clusterDataPos)
		zb.Write(cb.Bytes())
		if err := os.WriteFile(zimPath, zb.Bytes(), 0o644); err != nil {
			t.Fatalf("write mini zim: %v", err)
		}
	}

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.ensureMapMarkersTable()
	_, _ = db.Exec(`INSERT INTO map_markers (id, title, lat, lng, category, note) VALUES ('p1', 'Spring Creek', 40.10, -74.50, 'water', 'Fresh spring')`)

	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// #1 On-the-fly ZIM lookup without prior indexing
	zimHits := srv.searchLiveZIMs("Einstein light speed", 2)
	if len(zimHits) == 0 || !strings.Contains(zimHits[0].URL, "/read/zim/mini_wiki/") {
		t.Errorf("expected live ZIM hit for Einstein, got %+v", zimHits)
	}

	// #2 Remedy guide lookup
	remHits := searchRemedyGuide("burn aloe", 2)
	if len(remHits) == 0 || !strings.Contains(remHits[0].URL, "/field-guide?") {
		t.Errorf("expected Remedy guide hit, got %+v", remHits)
	}

	// #3 Drug label & pill imprint lookup
	dlHits := srv.searchDrugLabels(t.Context(), "Advil I-2", 2)
	if len(dlHits) == 0 || !strings.Contains(dlHits[0].Text, "Ibuprofen") {
		t.Errorf("expected DrugLabel hit for Ibuprofen, got %+v", dlHits)
	}

	// #4 Auto-indexed note synced into rag_documents on /ask load
	req := httptest.NewRequest(http.MethodGet, "/ask?zim=mini_wiki&article=C/Main_Page", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askHTML := w.Body.String()
	for _, want := range []string{`id="ark-ctx-gauge"`, `id="ark-ctx-ratio"`, `0/16384`, `id="ask-sources-only"`, `id="ask-protocol-mode"`, `id="ask-triage-bar"`, `ask-scope-pill`, `camp_checklist.md`} {
		if !strings.Contains(askHTML, want) {
			t.Errorf("expected /ask HTML to contain %q", want)
		}
	}

	// #5 ZIM reader includes #ark-ask-link and excludes text-selection popover
	req = httptest.NewRequest(http.MethodGet, "/read/zim/mini_wiki/C/Main_Page", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	zimHTML := w.Body.String()
	if !strings.Contains(zimHTML, `id="ark-ask-link"`) {
		t.Errorf("expected ZIM page HTML to contain id=\"ark-ask-link\"")
	}
	if strings.Contains(zimHTML, `ark-sel-popover`) {
		t.Errorf("expected ZIM page HTML not to contain ark-sel-popover")
	}

	// #7 Map Haversine context & action validation
	mapCtx := srv.queryMapWaypointsContext("nearest water source to 40.12, -74.51")
	if !strings.Contains(mapCtx, "Spring Creek") || !strings.Contains(mapCtx, "km") {
		t.Errorf("expected Haversine distance in map context, got %q", mapCtx)
	}
	actions := validateMapActions([]chatMapAction{{Title: "Camp", Lat: 40.1, Lng: -74.5}})
	if len(actions) != 1 || !strings.Contains(actions[0].MapURL, "/maps?lat=40.100000&lng=-74.500000") {
		t.Errorf("unexpected validated map action: %+v", actions)
	}

	// #8 Strict Sources Only short-circuits when scope='attached' has no sources
	strictBody := `{"question":"Unknown query","scope":"attached","sources_only":true,"stream":false}`
	req = httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(strictBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No verified local source found") {
		t.Errorf("expected strict sources_only short-circuit, got %d: %s", w.Code, w.Body.String())
	}

	// #10 Deterministic offline calculator
	calcOut := evalAskMathTool("Give 15 mg/kg for 70 kg; also check 100Ah 12V battery at 50W and 146.52 MHz")
	if !strings.Contains(calcOut, "1050.00 mg") || !strings.Contains(calcOut, "1200.00 Wh") || !strings.Contains(calcOut, "24.00 hours") || !strings.Contains(calcOut, "MHz") {
		t.Errorf("expected exact calculations in evalAskMathTool, got %q", calcOut)
	}

	// #12 jsonAnswerStreamer extracts unescaped answer tokens cleanly while streaming JSON
	var st jsonAnswerStreamer
	part1 := st.feed(`{"title":"Test","answer":"Line 1\n\"quoted`)
	part2 := st.feed(`\" end","references":[]}`)
	if part1+part2 != "Line 1\n\"quoted\" end" {
		t.Errorf("unexpected streamed JSON answer decode: %q", part1+part2)
	}

	// #12 + #13 + #9 + #11 End-to-end SSE streaming chat with scope="remedy", protocol_mode, triage, and context_max=16384
	sseReqBody := `{"question":"burn care aloe","scope":"remedy","protocol_mode":true,"triage_type":"symptom","stream":true}`
	req = httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(sseReqBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	sseOut := w.Body.String()
	for _, want := range []string{"event: token", "Cool burn gently", "event: done", `"context_max":16384`, `/maps?lat=40.100000`, `/field-guide?condition=burns`} {
		if !strings.Contains(sseOut, want) {
			t.Errorf("expected SSE stream to contain %q, got:\n%s", want, sseOut)
		}
	}
}

func TestAIModelStatusAndContextSetting(t *testing.T) {
	modelLoaded := false
	lmMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v0/models" {
			state := "not-loaded"
			loadedCtx := 0
			if modelLoaded {
				state = "loaded"
				loadedCtx = 32768
			}
			_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":"gemma-vlm","type":"vlm","arch":"gemma3","quantization":"Q4_K_M","state":%q,"max_context_length":131072,"loaded_context_length":%d,"capabilities":["tool_use"]}]}`, state, loadedCtx)
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"gemma-vlm"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer lmMock.Close()

	_, _, mux, _ := func() (*Server, *sql.DB, *http.ServeMux, func()) {
		tmpDir := t.TempDir()
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
		srv, err := NewServer(db, tmpDir)
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		m := http.NewServeMux()
		if err := srv.RegisterRoutes(m); err != nil {
			t.Fatalf("RegisterRoutes: %v", err)
		}
		return srv, db, m, func() {}
	}()

	// Save LM Studio URL + custom ai_context_length=16384 via /settings/ai
	form := url.Values{
		"ai_server_url":     {lmMock.URL},
		"ai_chat_model":     {"gemma-vlm"},
		"ai_context_length": {"16384"},
		"ai_embed_model":    {""},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings/ai", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect from POST /settings/ai, got %d", w.Code)
	}

	// Unloaded state: /api/ai/status reports model_loaded: false; /ask hides #ark-ctx-gauge and shows No Model Loaded
	req = httptest.NewRequest(http.MethodGet, "/api/ai/status", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 from /api/ai/status, got %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{`"server_online":true`, `"model_loaded":false`, `"context_length":16384`, `"max_context_length":131072`} {
		if !strings.Contains(body, want) {
			t.Errorf("unloaded status missing %s: %s", want, body)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/ask", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askUnloaded := w.Body.String()
	if !strings.Contains(askUnloaded, `badge badge-warning`) || !strings.Contains(askUnloaded, `>gemma-vlm<`) {
		t.Errorf("expected /ask to display yellow badge-warning with gemma-vlm when unloaded")
	}
	if !strings.Contains(askUnloaded, `id="ark-ctx-gauge"`) || !strings.Contains(askUnloaded, `display:none`) {
		t.Errorf("expected #ark-ctx-gauge to be hidden (display:none) when no model is loaded")
	}

	// Loaded state: /api/ai/status reports model_loaded: true, supports_vision: true; /ask shows green badge-success & gauge
	modelLoaded = true
	req = httptest.NewRequest(http.MethodGet, "/api/ai/status", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body = w.Body.String()
	for _, want := range []string{`"model_loaded":true`, `"loaded_model":"gemma-vlm"`, `"supports_vision":true`, `"supports_tools":true`, `"context_length":16384`} {
		if !strings.Contains(body, want) {
			t.Errorf("loaded status missing %s: %s", want, body)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/ask", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askLoaded := w.Body.String()
	if !strings.Contains(askLoaded, `badge badge-success`) || !strings.Contains(askLoaded, `>gemma-vlm<`) {
		t.Errorf("expected /ask to display green badge-success with gemma-vlm when loaded")
	}
	if !strings.Contains(askLoaded, `id="ark-ctx-gauge"`) || !strings.Contains(askLoaded, `display:inline-flex`) {
		t.Errorf("expected #ark-ctx-gauge to be visible (display:inline-flex) when model is loaded")
	}

	// Offline/unreachable server: /ask shows red badge-error "No Model Available" and hides gauge
	lmMock.Close()
	req = httptest.NewRequest(http.MethodGet, "/ask", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	askOffline := w.Body.String()
	if !strings.Contains(askOffline, `badge badge-error`) || !strings.Contains(askOffline, "No Model Available") {
		t.Errorf("expected /ask to display red badge-error No Model Available when server offline")
	}
}

func TestSettingsChatModelDropdownAndSystemClock(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. /settings renders <select id="ai_chat_model" ...> dropdown
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /settings status = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `<select id="ai_chat_model" name="ai_chat_model"`) {
		t.Errorf("expected /settings to render #ai_chat_model as a <select> dropdown")
	}

	// 2. /system renders #system-clock
	req = httptest.NewRequest(http.MethodGet, "/system", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /system status = %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `id="system-clock"`) {
		t.Errorf("expected /system to render #system-clock element")
	}

	// 3. /api/system/time returns source=device when offline and source=online when probe succeeds
	origProbe := onlineTimeProbeURL
	defer func() { onlineTimeProbeURL = origProbe }()

	onlineTimeProbeURL = ""
	req = httptest.NewRequest(http.MethodGet, "/api/system/time", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"device"`) {
		t.Errorf("expected offline /api/system/time source=device, got %d: %s", w.Code, w.Body.String())
	}

	timeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", time.Date(2026, 11, 19, 21, 55, 0, 0, time.UTC).Format(http.TimeFormat))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer timeSrv.Close()

	onlineTimeProbeURL = timeSrv.URL
	req = httptest.NewRequest(http.MethodGet, "/api/system/time", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source":"online"`) {
		t.Errorf("expected online /api/system/time source=online, got %d: %s", w.Code, w.Body.String())
	}
}

func TestStorageSpacePrecheckAndBlocking(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Check /api/storage/check-space on starter_pack and map_extract
	req := httptest.NewRequest(http.MethodGet, "/api/storage/check-space?type=preset&target=starter_pack", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"known_size":true`) {
		t.Fatalf("expected known_size:true from /api/storage/check-space, got %d: %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/storage/check-space?type=map_extract&target=united-states", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"known_size":true`) {
		t.Fatalf("expected known_size:true for united-states map extract, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Oversized download is blocked cleanly by POST /api/jobs (JSON 507 + form redirect ?err=)
	form := url.Values{
		"type":       {"kiwix_zim"},
		"target":     {"https://example.invalid/huge.zim"},
		"size_bytes": {"99999999999999999"},
	}
	req = httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusInsufficientStorage || !strings.Contains(w.Body.String(), `"status":"insufficient"`) {
		t.Errorf("expected HTTP 507 insufficient for oversized download, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAskMultiTurnContextAndBottomSpacer(t *testing.T) {
	var lastChatReqBody string
	aiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v0/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"test-llm","type":"llm","state":"loaded","max_context_length":16384,"loaded_context_length":16384}]}`))
		case "/v1/chat/completions":
			var b bytes.Buffer
			_, _ = b.ReadFrom(r.Body)
			lastChatReqBody = b.String()
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title\":\"Camp Water\",\"answer\":\"Use Sawyer squeeze first.\",\"references\":[]}"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer aiMock.Close()

	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`INSERT INTO settings (key, value) VALUES ('ai_server_url', ?), ('ai_chat_model', 'test-llm')`, aiMock.URL)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// Turn 1
	req1 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(`{"question":"What filter is in my camp checklist?"}`))
	req1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d: %s", w1.Code, w1.Body.String())
	}
	sessID := w1.Header().Get("X-Ark-Session-Id")
	if sessID == "" {
		t.Fatalf("expected X-Ark-Session-Id header on turn 1")
	}

	// Turn 2 using session_id -> must include Turn 1 question & answer in multi-turn context
	req2 := httptest.NewRequest(http.MethodPost, "/api/ai/chat", strings.NewReader(fmt.Sprintf(`{"question":"How do I backflush it?","session_id":%q}`, sessID)))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("turn 2 status = %d: %s", w2.Code, w2.Body.String())
	}
	for _, want := range []string{"Prior conversation history in this chat:", "What filter is in my camp checklist?", "Use Sawyer squeeze first."} {
		if !strings.Contains(lastChatReqBody, want) {
			t.Errorf("turn 2 LLM request missing prior context %q; got:\n%s", want, lastChatReqBody)
		}
	}

	// Also verify bottom whitespace CSS rules on #chat-messages
	cssReq := httptest.NewRequest(http.MethodGet, "/static/ark.css", nil)
	cssW := httptest.NewRecorder()
	mux.ServeHTTP(cssW, cssReq)
	if !strings.Contains(cssW.Body.String(), "#chat-messages::after") {
		t.Errorf("expected /static/ark.css to include #chat-messages::after bottom spacer")
	}
}

func TestSystemRuntimeZIMSearchAndAjaxDownloads(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. /api/system/runtime returns Native Mode JSON cleanly when no container engine attached
	req := httptest.NewRequest(http.MethodGet, "/api/system/runtime", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"label":"Native Mode"`) {
		t.Errorf("expected Native Mode runtime JSON, got %d: %s", w.Code, w.Body.String())
	}

	// 2. /system omits removed "Live Host Telemetry" and "Live (2s SSE)" text
	req = httptest.NewRequest(http.MethodGet, "/system", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	sysBody := w.Body.String()
	for _, removed := range []string{"Live Host Telemetry", "Live (2s SSE)"} {
		if strings.Contains(sysBody, removed) {
			t.Errorf("expected /system not to contain %q", removed)
		}
	}

	// 3. POST /api/jobs with Accept: application/json returns JSON {ok:true} without redirect
	form := url.Values{
		"type":       {"doc"},
		"target":     {"https://example.com/guide.pdf"},
		"size_bytes": {"1024"},
		"ajax":       {"1"},
	}
	req = httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Errorf("expected JSON 200 ok:true for AJAX download, got %d: %s", w.Code, w.Body.String())
	}

	// 4. GET /api/zim/suggest responds cleanly
	req = httptest.NewRequest(http.MethodGet, "/api/zim/suggest?stem=missing&q=water", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hits":[]`) {
		t.Errorf("expected JSON hits:[] on /api/zim/suggest, got %d: %s", w.Code, w.Body.String())
	}
}

func writeWikiTestZIM(t *testing.T, zimPath string) {
	t.Helper()
	type testEntry struct {
		url        string
		title      string
		html       string
		isRedirect bool
		targetIdx  uint32
	}
	entries := []testEntry{
		{url: "Main_Page", title: "Main Page", html: "<html><body><h1>Welcome</h1></body></html>"},
		{url: "United_States", title: "United States", html: "<html><body><h1>United States</h1><p>North American country.</p></body></html>"},
	}
	for i := 1; i <= 15; i++ {
		entries = append(entries, testEntry{
			url:   fmt.Sprintf("Water_compound_%02d", i),
			title: fmt.Sprintf("Water compound %02d", i),
			html:  fmt.Sprintf("<html><body><h1>Water compound %02d</h1></body></html>", i),
		})
	}
	// Exact match appears AFTER 15 prefix entries; Redirect USA, meta-refresh stub !Bang, and special-char URLs appear at end.
	entries = append(entries,
		testEntry{url: "Water", title: "Water", html: "<html><body><h1>Water</h1><p>H2O molecule.</p></body></html>"},
		testEntry{url: "USA", title: "USA", isRedirect: true, targetIdx: 1},
		testEntry{url: "!Bang", title: "!Bang", html: `<html><head><title>!Bang</title><meta http-equiv="refresh" content="0;URL='./United_States#Bangs'" /></head><body><a href="./United_States#Bangs">!Bang</a></body></html>`},
		testEntry{url: "5%_Nation", title: "5% Nation", html: "<html><body><h1>5% Nation</h1></body></html>"},
		testEntry{url: "What_Is_to_Be_Done?", title: "What Is to Be Done?", html: "<html><body><h1>What Is to Be Done?</h1></body></html>"},
		testEntry{url: "C#_(programming_language)", title: "C# (programming language)", html: "<html><body><h1>C#</h1></body></html>"},
	)

	var blobData bytes.Buffer
	var offs []uint32
	blobNum := uint32(0)
	entryBlobIdx := make([]uint32, len(entries))
	for i, e := range entries {
		if e.isRedirect {
			continue
		}
		entryBlobIdx[i] = blobNum
		offs = append(offs, uint32((len(entries)-2+1)*4)) // patched below
		_ = offs
		blobNum++
	}
	offs = make([]uint32, 0, blobNum+1)
	headerBytes := (blobNum + 1) * 4
	curBlobOff := headerBytes
	for _, e := range entries {
		if e.isRedirect {
			continue
		}
		offs = append(offs, uint32(curBlobOff))
		b := []byte(e.html)
		blobData.Write(b)
		curBlobOff += uint32(len(b))
	}
	offs = append(offs, uint32(curBlobOff))

	var uncompressed bytes.Buffer
	for _, off := range offs {
		_ = binary.Write(&uncompressed, binary.LittleEndian, off)
	}
	uncompressed.Write(blobData.Bytes())

	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	var clusterBuf bytes.Buffer
	clusterBuf.WriteByte(5)
	clusterBuf.Write(enc.EncodeAll(uncompressed.Bytes(), nil))

	mimeList := []byte("text/html;raw=true\x00\x00")
	mimePos := uint64(80)
	dirStart := mimePos + uint64(len(mimeList))
	var dirBuf bytes.Buffer
	entryOffs := make([]uint64, len(entries))
	for i, e := range entries {
		entryOffs[i] = dirStart + uint64(dirBuf.Len())
		if e.isRedirect {
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0xffff))
			dirBuf.WriteByte(0)
			dirBuf.WriteByte('C')
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, e.targetIdx)
		} else {
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0))
			dirBuf.WriteByte(0)
			dirBuf.WriteByte('C')
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, entryBlobIdx[i])
		}
		dirBuf.WriteString(e.url + "\x00")
		dirBuf.WriteString(e.title + "\x00")
	}

	urlPtrPos := dirStart + uint64(dirBuf.Len())
	clusterPtrPos := urlPtrPos + uint64(len(entries)*8)
	clusterDataPos := clusterPtrPos + 8

	// Sort URLPtrPos indices by URL (as required by ZIM spec) while keeping physical entry offsets in insertion order.
	sortedIdxs := make([]int, len(entries))
	for i := range sortedIdxs {
		sortedIdxs[i] = i
	}
	sort.Slice(sortedIdxs, func(i, j int) bool {
		return entries[sortedIdxs[i]].url < entries[sortedIdxs[j]].url
	})
	mainPageSortedIdx := uint32(0)
	targetSortedIdx := uint32(0)
	for si, origIdx := range sortedIdxs {
		if origIdx == 0 {
			mainPageSortedIdx = uint32(si)
		}
		if origIdx == 1 {
			targetSortedIdx = uint32(si)
		}
	}
	// Patch redirect targetIdx to point to sorted index of United_States
	dirBuf.Reset()
	for i, e := range entries {
		entryOffs[i] = dirStart + uint64(dirBuf.Len())
		if e.isRedirect {
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0xffff))
			dirBuf.WriteByte(0)
			dirBuf.WriteByte('C')
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, targetSortedIdx)
		} else {
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint16(0))
			dirBuf.WriteByte(0)
			dirBuf.WriteByte('C')
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, uint32(0))
			_ = binary.Write(&dirBuf, binary.LittleEndian, entryBlobIdx[i])
		}
		dirBuf.WriteString(e.url + "\x00")
		dirBuf.WriteString(e.title + "\x00")
	}

	var zimBuf bytes.Buffer
	var hdr [80]byte
	binary.LittleEndian.PutUint32(hdr[0:4], ai.ZIMMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], 6)
	binary.LittleEndian.PutUint16(hdr[6:8], 3)
	binary.LittleEndian.PutUint32(hdr[24:28], uint32(len(entries)))
	binary.LittleEndian.PutUint32(hdr[28:32], 1)
	binary.LittleEndian.PutUint64(hdr[32:40], urlPtrPos)
	binary.LittleEndian.PutUint64(hdr[40:48], ^uint64(0)) // v6.3 style: no TitlePtrPos
	binary.LittleEndian.PutUint64(hdr[48:56], clusterPtrPos)
	binary.LittleEndian.PutUint64(hdr[56:64], mimePos)
	binary.LittleEndian.PutUint32(hdr[64:68], mainPageSortedIdx)
	binary.LittleEndian.PutUint64(hdr[72:80], clusterDataPos+uint64(clusterBuf.Len()))
	zimBuf.Write(hdr[:])
	zimBuf.Write(mimeList)
	zimBuf.Write(dirBuf.Bytes())
	for _, origIdx := range sortedIdxs {
		_ = binary.Write(&zimBuf, binary.LittleEndian, entryOffs[origIdx])
	}
	_ = binary.Write(&zimBuf, binary.LittleEndian, clusterDataPos)
	zimBuf.Write(clusterBuf.Bytes())

	if err := os.WriteFile(zimPath, zimBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write zim: %v", err)
	}
}

func TestZIMSearchRedirectsPaginationAndTOC(t *testing.T) {
	tmpDir := t.TempDir()
	zimDir := filepath.Join(tmpDir, "zim")
	if err := os.MkdirAll(zimDir, 0o755); err != nil {
		t.Fatalf("mkdir zim: %v", err)
	}
	zimPath := filepath.Join(zimDir, "wiki_test.zim")
	writeWikiTestZIM(t, zimPath)

	arc, err := getZIMArchive(zimPath, "wiki_test")
	if err != nil {
		t.Fatalf("getZIMArchive: %v", err)
	}

	// Exact title "Water" placed after 15 prefix entries must rank first even with limit=5
	if hits := arc.searchTitles("water", 5); len(hits) == 0 || hits[0].title != "Water" {
		t.Errorf("searchTitles(\"water\", 5) expected exact \"Water\" first, got %+v", hits)
	}
	if hits := arc.scanTitlesStreaming("water", []string{"water"}, 5); len(hits) == 0 || hits[0].title != "Water" {
		t.Errorf("scanTitlesStreaming(\"water\", 5) expected exact \"Water\" first, got %+v", hits)
	}
	// Redirect entry USA (mimeID == 0xffff) must also be searchable
	if hits := arc.searchTitles("usa", 10); len(hits) == 0 || hits[0].url != "USA" {
		t.Errorf("searchTitles(\"usa\") expected redirect \"USA\", got %+v", hits)
	}
	if hits := arc.scanTitlesStreaming("usa", []string{"usa"}, 10); len(hits) == 0 || hits[0].url != "USA" {
		t.Errorf("scanTitlesStreaming(\"usa\") expected redirect \"USA\", got %+v", hits)
	}

	srv, err := NewServer(nil, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// /api/zim/pages pagination + filter (must exclude binary redirects like USA and meta-refresh stubs like !Bang)
	req := httptest.NewRequest(http.MethodGet, "/api/zim/pages?stem=wiki_test&offset=0&limit=50", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("/api/zim/pages status %d: %s", w.Code, w.Body.String())
	}
	var pgResp struct {
		Pages      []struct{ Title, URL string } `json:"pages"`
		Total      int                           `json:"total"`
		NextOffset int                           `json:"next_offset"`
		HasMore    bool                          `json:"has_more"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pgResp); err != nil {
		t.Fatalf("decode /api/zim/pages: %v", err)
	}
	if pgResp.Total != 21 || len(pgResp.Pages) != 21 {
		t.Errorf("expected 21 real visitable pages in /api/zim/pages (excluding USA and !Bang), got total=%d len=%d", pgResp.Total, len(pgResp.Pages))
	}
	for _, p := range pgResp.Pages {
		if p.Title == "!Bang" || p.Title == "USA" {
			t.Errorf("expected redirect/stub %q to be excluded from /api/zim/pages", p.Title)
		}
		// Every single URL returned in /api/zim/pages must resolve to HTTP 200 OK (including %, ?, # titles)
		pReq := httptest.NewRequest(http.MethodGet, p.URL, nil)
		pW := httptest.NewRecorder()
		mux.ServeHTTP(pW, pReq)
		if pW.Code != http.StatusOK {
			t.Errorf("TOC page %q URL %q returned status %d instead of 200", p.Title, p.URL, pW.Code)
		}
	}
	// Also verify unescaped trailing '?' fallback resolves cleanly
	qReq := httptest.NewRequest(http.MethodGet, "/read/zim/wiki_test/C/What_Is_to_Be_Done?", nil)
	qW := httptest.NewRecorder()
	mux.ServeHTTP(qW, qReq)
	if qW.Code != http.StatusOK {
		t.Errorf("expected unescaped trailing '?' article URL to resolve 200 OK, got %d", qW.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/zim/pages?stem=wiki_test&q=united", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "United States") {
		t.Errorf("expected filtered /api/zim/pages to include United States, got %d: %s", w.Code, w.Body.String())
	}

	// Rendered article has collapsible left TOC panel defaulted collapsed with per-item localStorage key
	req = httptest.NewRequest(http.MethodGet, "/read/zim/wiki_test/C/Main_Page", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	body := w.Body.String()
	for _, want := range []string{`id="ark-toc-toggle"`, `id="ark-toc-panel"`, `data-stem="wiki_test"`, `ark_zim_toc_open_`, `translateX(-100%)`} {
		if w.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("expected ZIM page HTML to contain %q, status=%d", want, w.Code)
		}
	}
}

func TestRealWikipediaZIMSearchIfPresent(t *testing.T) {
	wikiPath := filepath.Join("..", "..", "data", "zim", "wikipedia_en_top_mini_2026-06.zim")
	if _, err := os.Stat(wikiPath); err != nil {
		t.Skipf("wikipedia mini zim not present locally: %v", err)
	}
	arc, err := getZIMArchive(wikiPath, "wikipedia_en_top_mini_2026-06")
	if err != nil {
		t.Fatalf("open wikipedia zim: %v", err)
	}
	for _, q := range []string{"water", "albert einstein", "usa"} {
		hits := arc.searchTitles(q, 10)
		if len(hits) == 0 {
			t.Errorf("expected hits for %q in %s, got 0", q, wikiPath)
		}
	}
	pages, total, hasMore := arc.listPages(0, 20, "")
	if len(pages) != 20 || total < 1000 || !hasMore {
		t.Errorf("unexpected wikipedia listPages(0,20): len=%d total=%d hasMore=%v", len(pages), total, hasMore)
	}
	zimGlob, _ := filepath.Glob(filepath.Join("..", "..", "data", "zim", "*.zim"))
	for _, zp := range zimGlob {
		stem := strings.TrimSuffix(filepath.Base(zp), ".zim")
		a, aerr := getZIMArchive(zp, stem)
		if aerr != nil {
			t.Errorf("getZIMArchive(%s): %v", stem, aerr)
			continue
		}
		pgs, tot, hm := a.listPages(0, 15, "")
		if len(pgs) == 0 || tot == 0 {
			t.Errorf("ZIM %s returned 0 pages from listPages (count=%d, hasMore=%v)", stem, a.hdr.ArticleCount, hm)
		}
		var sample []string
		for i := 0; i < len(pgs) && i < 8; i++ {
			sample = append(sample, fmt.Sprintf("%q (%s)", pgs[i].title, pgs[i].url))
		}
		t.Logf("ZIM %-34s totalPages=%-6d sample=%v", stem, tot, sample)
		if strings.Contains(stem, "wikipedia") {
			for _, p := range pgs {
				if p.title == "!Bang" || p.title == "%CONFIG%" || p.title == "%APPEND%" || strings.Contains(p.title, "\"Crazy\"") {
					t.Errorf("unexpected redirect stub in wikipedia TOC pages: %+v", p)
				}
			}
		}
	}
}

func TestAskAIQueryNeedsLocalKnowledge(t *testing.T) {
	noToolCases := []string{"hi", "Hello!", "thanks!", "My name is Gabe", "tell me a joke", "what is 25 * 4?", "how are you?"}
	for _, q := range noToolCases {
		hasCalc := evalAskMathTool(q) != ""
		if queryNeedsLocalKnowledge(q, "all", "", "", false, hasCalc) {
			t.Errorf("expected queryNeedsLocalKnowledge(%q) == false", q)
		}
	}
	needToolCases := []string{"water purification", "dosage of ibuprofen", "search wikipedia for einstein", "cite local notes on welding"}
	for _, q := range needToolCases {
		hasCalc := evalAskMathTool(q) != ""
		if !queryNeedsLocalKnowledge(q, "all", "", "", false, hasCalc) {
			t.Errorf("expected queryNeedsLocalKnowledge(%q) == true", q)
		}
	}
}

func TestFeaturesLANDropOPDSAndCalculators(t *testing.T) {
	tmpDir := t.TempDir()
	for _, sub := range []string{"zim", "media", "docs"} {
		if err := os.MkdirAll(filepath.Join(tmpDir, sub), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	writeWikiTestZIM(t, filepath.Join(tmpDir, "zim", "wiki_test.zim"))
	if err := os.WriteFile(filepath.Join(tmpDir, "media", "survival_manual.epub"), []byte("FAKE_EPUB_BYTES"), 0o644); err != nil {
		t.Fatalf("write epub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "docs", "water_guide.pdf"), []byte("%PDF-1.4\n"), 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Calculators page (#35) renders offline with all 5 tabs and zero CDN links
	req := httptest.NewRequest(http.MethodGet, "/tools", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	toolsHTML := w.Body.String()
	for _, want := range []string{`id="calc-select"`, `value="graph"`, `value="dosage"`, `value="solar"`, `value="radio"`, `value="coords"`, `value="units"`, `value="celestial"`, `id="gc-canvas"`, `id="gc-settings-pop"`, `id="gc-keypad"`, `title="Select calculator tool"`} {
		if w.Code != http.StatusOK || !strings.Contains(toolsHTML, want) {
			t.Errorf("expected /tools (status=%d) to contain %q", w.Code, want)
		}
	}
	if strings.Contains(toolsHTML, "<strong>Inputs:</strong>") || strings.Contains(toolsHTML, "<strong>Outputs:</strong>") {
		t.Errorf("/tools must omit bottom Inputs/Outputs lists")
	}
	if !strings.Contains(toolsHTML, `title="`) {
		t.Errorf("expected /tools to contain title tooltips")
	}
	if strings.Contains(toolsHTML, `<span class="badge badge-success">Local</span>`) {
		t.Errorf("/tools must omit Local badge")
	}
	if strings.Contains(toolsHTML, "cdn.jsdelivr.net") || strings.Contains(toolsHTML, "unpkg.com") {
		t.Errorf("/tools must not reference external CDNs")
	}
	if strings.Contains(toolsHTML, "r=sin(3") || strings.Contains(toolsHTML, "<title>Field Calculators — Ark Offline") {
		t.Errorf("/tools must omit old hint text and Offline in page title")
	}
	logoReq := httptest.NewRequest(http.MethodGet, "/static/ark-logo.png", nil)
	logoW := httptest.NewRecorder()
	mux.ServeHTTP(logoW, logoReq)
	if logoW.Code != http.StatusOK || logoW.Body.Len() < 100 {
		t.Errorf("expected /static/ark-logo.png to serve PNG, got %d len=%d", logoW.Code, logoW.Body.Len())
	}
	if !strings.Contains(toolsHTML, `src="/static/ark-logo.png"`) {
		t.Errorf("expected layout to include /static/ark-logo.png next to Ark brand")
	}

	// 2. Settings renders toggles for LAN Drop and OPDS Feed
	req = httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `name="lan_drop_enabled"`) || !strings.Contains(w.Body.String(), `name="opds_enabled"`) {
		t.Errorf("expected /settings to render lan_drop_enabled and opds_enabled toggles")
	}

	// 3. LAN Drop (#41): post text + multipart file, fetch list, download file, delete post
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("author", "Radio Desk")
	_ = mw.WriteField("category", "Alert")
	_ = mw.WriteField("message", "Battery bank charged 100%")
	fw, _ := mw.CreateFormFile("file", "../notes.txt")
	_, _ = fw.Write([]byte("checklist-ok"))
	_ = mw.Close()

	req = httptest.NewRequest(http.MethodPost, "/api/lan-drop/post?ajax=1", &body)
	req.RemoteAddr = "192.168.1.42:54321"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/lan-drop/post failed %d: %s", w.Code, w.Body.String())
	}
	var postResp struct {
		OK   bool            `json:"ok"`
		Post LANDropPostView `json:"post"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &postResp); err != nil || !postResp.OK || postResp.Post.FileURL == "" {
		t.Fatalf("unexpected LAN drop post response: %v %s", err, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, postResp.Post.FileURL, nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "checklist-ok" {
		t.Errorf("expected uploaded file bytes, got %d: %q", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/lan-drop/posts?device=remote", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Battery bank charged 100%") || !strings.Contains(w.Body.String(), "192.168.1.42") {
		t.Errorf("expected posted message and connected device in /api/lan-drop/posts?device=remote, got %d: %s", w.Code, w.Body.String())
	}

	delForm := url.Values{"id": {postResp.Post.ID}}
	req = httptest.NewRequest(http.MethodPost, "/api/lan-drop/delete?ajax=1", strings.NewReader(delForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("delete LAN drop post failed: %d", w.Code)
	}

	// 4. OPDS Feed (#42): root, media, zim, search, opensearch, and direct file acquisition
	for _, ep := range []string{"/opds", "/opds/media", "/opds/all", "/opds/zim", "/opds/zim/wiki_test", "/opds/search?q=survival", "/opds/opensearch.xml"} {
		req = httptest.NewRequest(http.MethodGet, ep, nil)
		w = httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("OPDS endpoint %s returned %d: %s", ep, w.Code, w.Body.String())
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/opds/media", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), "/opds/files/media/survival_manual.epub") || !strings.Contains(w.Body.String(), "/opds/files/docs/water_guide.pdf") {
		t.Errorf("expected /opds/media to list EPUB and PDF acquisition links, got: %s", w.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/opds/files/media/survival_manual.epub", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "FAKE_EPUB_BYTES" {
		t.Errorf("expected /opds/files download to return EPUB bytes, got %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/opds/files/media/..%2Fzim%2Fwiki_test.zim", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code == http.StatusOK {
		t.Errorf("expected path traversal via /opds/files to be rejected")
	}

	// 5. Disable both LAN Drop and OPDS via Settings and confirm enforcement
	offForm := url.Values{
		"device_name": {"Ark"},
		"port":        {"8080"},
		"lan_enabled": {"on"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(offForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/general returned %d", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/lan-drop/posts", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for disabled /api/lan-drop/posts, got %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/lan-drop", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "LAN Drop is currently turned off") {
		t.Errorf("expected /lan-drop disabled notice, got %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/opds", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for disabled /opds, got %d", w.Code)
	}
}

func TestRemoteAccessBlocksSettingsAndSystemAndHidesCommandNav(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)

	server, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := server.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	blockedRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/system"},
		{http.MethodGet, "/jobs"},
		{http.MethodPost, "/settings/general"},
		{http.MethodPost, "/settings/ai"},
		{http.MethodPost, "/settings/downloads"},
		{http.MethodPost, "/settings/usb-export"},
		{http.MethodPost, "/settings/usb-profile"},
		{http.MethodPost, "/settings/lan-allowlist/add"},
		{http.MethodPost, "/settings/lan-allowlist/clear"},
		{http.MethodPost, "/settings/restart"},
		{http.MethodPost, "/settings/shutdown"},
		{http.MethodGet, "/api/system/runtime"},
		{http.MethodGet, "/api/system/time"},
		{http.MethodGet, "/api/system/sse"},
		{http.MethodPost, "/api/system/install-runtime"},
	}
	for _, rt := range blockedRoutes {
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.RemoteAddr = "192.168.1.42:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("remote %s %s expected 403 Forbidden, got %d", rt.method, rt.path, w.Code)
		}
	}

	// Remote GET /settings serves ONLY the isolated client-side preferences template (zero server config leaked).
	{
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		req.RemoteAddr = "192.168.1.42:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("remote GET /settings expected 200 (client settings), got %d", w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, "This Device Settings") || !strings.Contains(body, `id="cs-theme"`) {
			t.Errorf("remote GET /settings should render client-side preferences")
		}
		for _, leak := range []string{`action="/settings/general"`, `action="/settings/ai"`, `action="/settings/shutdown"`, `action="/settings/usb-export"`, "Trusted LAN Devices", "LAN Passcode / PIN"} {
			if strings.Contains(body, leak) {
				t.Errorf("remote GET /settings leaked host-only settings content: %q", leak)
			}
		}
	}

	// Remote requests to regular pages hide the Command sidebar section and /system, while exposing client /settings.
	for _, path := range []string{"/", "/library", "/ask", "/lan-drop"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "192.168.1.42:54321"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("remote GET %s expected 200, got %d", path, w.Code)
		}
		body := w.Body.String()
		if strings.Contains(body, `<div class="nav-section-label">Command</div>`) || strings.Contains(body, `href="/system"`) {
			t.Errorf("remote GET %s should hide Command sidebar section and /system link", path)
		}
		if !strings.Contains(body, `href="/settings"`) {
			t.Errorf("remote GET %s should show client Settings link", path)
		}
	}

	// Local requests (IPv4 and IPv6 loopback) can access /system and /settings and see the Command sidebar section.
	for _, addr := range []string{"127.0.0.1:54321", "[::1]:54321"} {
		req := httptest.NewRequest(http.MethodGet, "/library", nil)
		req.RemoteAddr = addr
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		body := w.Body.String()
		if !strings.Contains(body, `<div class="nav-section-label">Command</div>`) || !strings.Contains(body, `href="/system"`) || !strings.Contains(body, `href="/settings"`) {
			t.Errorf("local GET /library (%s) should show Command sidebar links", addr)
		}
		for _, path := range []string{"/system", "/settings"} {
			req = httptest.NewRequest(http.MethodGet, path, nil)
			req.RemoteAddr = addr
			w = httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Errorf("local GET %s (%s) expected 200, got %d", path, addr, w.Code)
			}
		}
	}
}

func TestRemoteDeleteAndDownloadRestrictionsAndPeerDiscovery(t *testing.T) {
	// Peer B (remote Ark instance on LAN with a real document)
	peerBDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(peerBDir, "media", "docs"), 0o755)
	peerFile := filepath.Join(peerBDir, "media", "docs", "field_manual.pdf")
	_ = os.WriteFile(peerFile, []byte("%PDF-1.4 peer manual bytes"), 0o644)

	dbB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open dbB: %v", err)
	}
	defer dbB.Close()
	_, _ = dbB.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = dbB.Exec(`INSERT INTO settings (key, value) VALUES ('device_name', 'Workshop-PC')`)
	srvB, err := NewServer(dbB, peerBDir)
	if err != nil {
		t.Fatalf("NewServer B: %v", err)
	}
	muxB := http.NewServeMux()
	_ = srvB.RegisterRoutes(muxB)
	tsB := httptest.NewServer(muxB)
	defer tsB.Close()

	// Peer A (this computer)
	peerADir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(peerADir, "media", "docs"), 0o755)
	_ = os.WriteFile(filepath.Join(peerADir, "media", "docs", "local_guide.pdf"), []byte("%PDF-1.4 local"), 0o644)

	dbA, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open dbA: %v", err)
	}
	defer dbA.Close()
	_, _ = dbA.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = dbA.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, error_msg TEXT, bytes_downloaded INTEGER, total_bytes INTEGER, eta_seconds INTEGER, metadata TEXT, created_at DATETIME, updated_at DATETIME, completed_at DATETIME)`)
	_, _ = dbA.Exec(`INSERT INTO settings (key, value) VALUES ('peer_manual_hosts', ?)`, tsB.URL)

	srvA, err := NewServer(dbA, peerADir)
	if err != nil {
		t.Fatalf("NewServer A: %v", err)
	}
	srvA.SetQueueManager(jobs.NewQueueManager(jobs.NewJobStore(dbA), jobs.QueueConfig{}))
	muxA := http.NewServeMux()
	_ = srvA.RegisterRoutes(muxA)

	// 1. Remote devices are blocked from ALL delete & download endpoints, while still able to download installed media
	remoteBlocked := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/jobs", "type=doc&target=https://example.com/a.pdf"},
		{http.MethodPost, "/api/library/delete", "rel_path=media/docs/local_guide.pdf"},
		{http.MethodPost, "/api/lan-drop/delete", "id=1"},
		{http.MethodPost, "/api/maps/pins", "action=delete&id=1"},
		{http.MethodPost, "/api/ai/sessions/delete", "id=1"},
		{http.MethodPost, "/api/ai/knowledge/remove", "id=1"},
		{http.MethodPost, "/api/apps/uninstall", "id=convertx"},
		{http.MethodPost, "/api/peers/pull", "peer_base_url=" + url.QueryEscape(tsB.URL) + "&rel_path=media/docs/field_manual.pdf"},
	}
	for _, tc := range remoteBlocked {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "192.168.1.99:55555"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		muxA.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("remote %s %s expected 403, got %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}

	// Remote device can still download already-installed media
	req := httptest.NewRequest(http.MethodGet, "/media/docs/local_guide.pdf", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w := httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "local") {
		t.Errorf("expected remote GET /media/docs/local_guide.pdf to succeed, got %d", w.Code)
	}

	// Remote /library hides #ctx-delete and omits category filter presets; remote /get-content disables download buttons
	req = httptest.NewRequest(http.MethodGet, "/library", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	libRemoteBody := w.Body.String()
	if strings.Contains(libRemoteBody, `id="ctx-delete"`) {
		t.Errorf("expected remote /library to hide #ctx-delete")
	}
	if strings.Contains(libRemoteBody, "ZIM Archives") || strings.Contains(libRemoteBody, "/library?cat=Music") {
		t.Errorf("expected /library to omit category filter preset buttons")
	}
	req = httptest.NewRequest(http.MethodGet, "/get-content", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `disabled title="Downloads are only available on the host computer"`) {
		t.Errorf("expected remote /get-content to grey out download buttons")
	}

	// 2. Peer A discovers Peer B via /api/peers/list (both local and remote devices) and proxies peer content via /peer/<id>/...
	req = httptest.NewRequest(http.MethodGet, "/api/peers/list", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Workshop-PC") || !strings.Contains(w.Body.String(), "field_manual.pdf") {
		t.Fatalf("expected remote /api/peers/list to return Workshop-PC with field_manual.pdf, got %d: %s", w.Code, w.Body.String())
	}
	var peerListResp struct {
		Peers []PeerLibraryView `json:"peers"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &peerListResp)
	if len(peerListResp.Peers) != 1 || peerListResp.Peers[0].ID == "" {
		t.Fatalf("expected 1 peer with ID, got %+v", peerListResp.Peers)
	}
	peerProxyReq := httptest.NewRequest(http.MethodGet, "/peer/"+url.PathEscape(peerListResp.Peers[0].ID)+"/media/docs/field_manual.pdf", nil)
	peerProxyReq.RemoteAddr = "192.168.1.99:55555"
	peerProxyW := httptest.NewRecorder()
	muxA.ServeHTTP(peerProxyW, peerProxyReq)
	if peerProxyW.Code != http.StatusOK || !strings.Contains(peerProxyW.Body.String(), "peer manual bytes") {
		t.Errorf("expected /peer/<id>/media/docs/field_manual.pdf to proxy peer file, got %d: %s", peerProxyW.Code, peerProxyW.Body.String())
	}

	// 3. Peer A pulls field_manual.pdf from Peer B via POST /api/peers/pull
	pullForm := url.Values{
		"peer_base_url": {tsB.URL},
		"rel_path":      {"media/docs/field_manual.pdf"},
		"title":         {"Field Manual"},
	}
	req = httptest.NewRequest(http.MethodPost, "/api/peers/pull", strings.NewReader(pullForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), `"job_id":"peer-`) {
		t.Fatalf("expected /api/peers/pull to queue job, got %d: %s", w.Code, w.Body.String())
	}

	// If file already exists locally, /api/peers/pull skips it
	_ = os.WriteFile(filepath.Join(peerADir, "media", "docs", "field_manual.pdf"), []byte("already here"), 0o644)
	req = httptest.NewRequest(http.MethodPost, "/api/peers/pull", strings.NewReader(pullForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skipped":true`) {
		t.Errorf("expected /api/peers/pull to skip existing file, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Peer B disallows downloads -> /api/peers/download returns 403
	_, _ = dbB.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('peer_allow_downloads', 'false')`)
	resp, err := http.Get(tsB.URL + "/api/peers/download?rel=media/docs/field_manual.pdf")
	if err != nil {
		t.Fatalf("GET peer download: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("expected 403 when peer_allow_downloads=false, got %d", resp.StatusCode)
	}

	// 5. Peer B disables discoverability -> /api/peers/list omits Workshop-PC
	_, _ = dbB.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('peer_discoverable', 'false')`)
	req = httptest.NewRequest(http.MethodGet, "/api/peers/list", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	muxA.ServeHTTP(w, req)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Workshop-PC") {
		t.Errorf("expected /api/peers/list to omit non-discoverable peer, got %d: %s", w.Code, w.Body.String())
	}
}

func TestMeshRadioBridgeAndCelestialTracker(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME)`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Home page lists LoRa Radio natively and opens it in the same tab (no target="_blank")
	homeW := httptest.NewRecorder()
	mux.ServeHTTP(homeW, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeW.Code != http.StatusOK || !strings.Contains(homeW.Body.String(), "LoRa Radio") || strings.Contains(homeW.Body.String(), `href="/mesh" target="_blank"`) {
		t.Errorf("expected Home page /mesh link to open in the same tab without target=_blank")
	}

	// 2. /mesh renders USB + Bluetooth + Meshtastic/MeshCore UI offline
	req := httptest.NewRequest(http.MethodGet, "/mesh", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	meshHTML := w.Body.String()
	for _, want := range []string{"LoRa Radio", "Connect USB", "Connect Bluetooth", "MeshCore", `id="mesh-msg-feed"`, `id="mesh-nodes-tbody"`, `id="mesh-my-node-info"`, `id="mesh-btn-settings"`, `id="mesh-settings-modal"`, `/static/mesh-settings.js`, `title="Open firmware-specific settings`} {
		if w.Code != http.StatusOK || !strings.Contains(meshHTML, want) {
			t.Errorf("expected /mesh (status=%d) to contain %q", w.Code, want)
		}
	}
	msW := httptest.NewRecorder()
	mux.ServeHTTP(msW, httptest.NewRequest(http.MethodGet, "/static/mesh-settings.js", nil))
	if msW.Code != http.StatusOK || !strings.Contains(msW.Body.String(), "saveMeshtasticBatch") || !strings.Contains(msW.Body.String(), "saveMeshCoreSection") || !strings.Contains(msW.Body.String(), "sendGenericAT") {
		t.Errorf("expected /static/mesh-settings.js 200 with multi-firmware handlers, got %d", msW.Code)
	}
	if strings.Contains(meshHTML, "cdn.jsdelivr.net") || strings.Contains(meshHTML, "unpkg.com") {
		t.Errorf("expected /mesh to have zero external CDN references")
	}

	// 3. Mesh API persistence (local write, remote read-only)
	nodeForm := url.Values{"node_id": {"!a1b2c3d4"}, "short_name": {"BASE"}, "long_name": {"Base Camp"}, "protocol": {"meshtastic"}, "lat": {"45.5"}, "lng": {"-122.6"}, "battery": {"92"}, "snr": {"8.5"}}
	req = httptest.NewRequest(http.MethodPost, "/api/mesh/node", strings.NewReader(nodeForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/mesh/node status=%d: %s", w.Code, w.Body.String())
	}

	msgForm := url.Values{"protocol": {"meshtastic"}, "direction": {"rx"}, "channel": {"0"}, "from_id": {"!a1b2c3d4"}, "from_name": {"Base Camp"}, "to_id": {"^all"}, "body": {"Radio check loud and clear"}}
	req = httptest.NewRequest(http.MethodPost, "/api/mesh/message", strings.NewReader(msgForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/mesh/message status=%d: %s", w.Code, w.Body.String())
	}

	// Remote read allowed, remote write blocked
	req = httptest.NewRequest(http.MethodGet, "/api/mesh/state", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Radio check loud and clear") || !strings.Contains(w.Body.String(), "Base Camp") {
		t.Errorf("expected remote GET /api/mesh/state to return persisted node and message, got %d: %s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/api/mesh/clear", nil)
	req.RemoteAddr = "192.168.1.99:55555"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected remote POST /api/mesh/clear to return 403, got %d", w.Code)
	}

	// 4. /tools includes Celestial & Stars tracker tab with moon phase and compass
	req = httptest.NewRequest(http.MethodGet, "/tools", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	toolsHTML := w.Body.String()
	for _, want := range []string{"Celestial &amp; Stars", `id="tab-celestial"`, `id="cel-canvas"`, `id="cel-moon-canvas"`, `id="cel-heading"`, `id="cel-lat"`, `id="cel-lon"`, `id="cel-opt-mw"`, `id="cel-opt-dso"`, `id="cel-opt-ecliptic"`} {
		if w.Code != http.StatusOK || !strings.Contains(toolsHTML, want) {
			t.Errorf("expected /tools to contain %q", want)
		}
	}
	if strings.Contains(toolsHTML, `id="cel-ephem-tbody"`) || strings.Contains(toolsHTML, `id="cel-target-card"`) {
		t.Errorf("expected /tools not to include removed cel-ephem-tbody or cel-target-card")
	}
}

func TestSecurityHeadersCSRFPINAllowlistAndPeerHardening(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, error_msg TEXT, bytes_downloaded INTEGER, total_bytes INTEGER, eta_seconds INTEGER, metadata TEXT, created_at DATETIME, updated_at DATETIME, completed_at DATETIME)`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.SetQueueManager(jobs.NewQueueManager(jobs.NewJobStore(db), jobs.QueueConfig{}))
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	handler := srv.WrapWithSecurity(mux)

	// 1. Security headers + local CSRF Origin check
	req := httptest.NewRequest(http.MethodGet, "/library", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "SAMEORIGIN" || w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Errorf("missing expected security headers: %v", w.Header())
	}
	csrfReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader("device_name=Evil"))
	csrfReq.RemoteAddr = "127.0.0.1:12345"
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrfW := httptest.NewRecorder()
	handler.ServeHTTP(csrfW, csrfReq)
	if csrfW.Code != http.StatusForbidden {
		t.Errorf("expected cross-origin local POST to return 403, got %d", csrfW.Code)
	}

	// Origin: null (sandboxed iframe / data: URI) and non-loopback Referer must also be rejected
	nullOriginReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader("device_name=Evil"))
	nullOriginReq.RemoteAddr = "127.0.0.1:12345"
	nullOriginReq.Header.Set("Origin", "null")
	nullOriginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	nullOriginW := httptest.NewRecorder()
	handler.ServeHTTP(nullOriginW, nullOriginReq)
	if nullOriginW.Code != http.StatusForbidden {
		t.Errorf("expected Origin: null local POST to return 403, got %d", nullOriginW.Code)
	}
	badRefReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader("device_name=Evil"))
	badRefReq.RemoteAddr = "127.0.0.1:12345"
	badRefReq.Header.Set("Referer", "https://evil.example/attack")
	badRefReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badRefW := httptest.NewRecorder()
	handler.ServeHTTP(badRefW, badRefReq)
	if badRefW.Code != http.StatusForbidden {
		t.Errorf("expected cross-origin Referer local POST to return 403, got %d", badRefW.Code)
	}

	// Enabling LAN passcode without entering one (when no hash exists) must fail loudly with err=
	emptyPassForm := url.Values{
		"device_name":          {"Ark"},
		"port":                 {"8080"},
		"lan_enabled":          {"on"},
		"lan_passcode_enabled": {"on"},
	}
	emptyPassReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(emptyPassForm.Encode()))
	emptyPassReq.RemoteAddr = "127.0.0.1:12345"
	emptyPassReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	emptyPassW := httptest.NewRecorder()
	handler.ServeHTTP(emptyPassW, emptyPassReq)
	if emptyPassW.Code != http.StatusSeeOther || !strings.Contains(emptyPassW.Header().Get("Location"), "err=") {
		t.Errorf("expected enabling LAN passcode without PIN to redirect with err=, got %d -> %s", emptyPassW.Code, emptyPassW.Header().Get("Location"))
	}
	if srv.isSettingEnabled("lan_passcode_enabled", false) {
		t.Errorf("expected lan_passcode_enabled to remain false when no passcode was provided")
	}

	// Invalid IP rejected by manual allowlist add
	badIPReq := httptest.NewRequest(http.MethodPost, "/settings/lan-allowlist/add", strings.NewReader("ip=not-an-ip"))
	badIPReq.RemoteAddr = "127.0.0.1:12345"
	badIPReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badIPW := httptest.NewRecorder()
	handler.ServeHTTP(badIPW, badIPReq)
	if badIPW.Code != http.StatusSeeOther || !strings.Contains(badIPW.Header().Get("Location"), "err=") {
		t.Errorf("expected invalid IP allowlist add to redirect with err=, got %d -> %s", badIPW.Code, badIPW.Header().Get("Location"))
	}

	// 2. Peer proxy blocks admin paths & /api/peers/pull blocks arbitrary SSRF URLs
	srv.peerByID.Store("peer-1", "http://192.168.1.50:8080")
	pReq := httptest.NewRequest(http.MethodGet, "/peer/peer-1/settings", nil)
	pReq.RemoteAddr = "127.0.0.1:12345"
	pW := httptest.NewRecorder()
	handler.ServeHTTP(pW, pReq)
	if pW.Code != http.StatusForbidden {
		t.Errorf("expected /peer/peer-1/settings to return 403, got %d", pW.Code)
	}
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/peers/pull", strings.NewReader("peer_base_url=http://169.254.169.254&rel_path=media/docs/a.pdf"))
	ssrfReq.RemoteAddr = "127.0.0.1:12345"
	ssrfReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ssrfW := httptest.NewRecorder()
	handler.ServeHTTP(ssrfW, ssrfReq)
	if ssrfW.Code != http.StatusForbidden {
		t.Errorf("expected SSRF /api/peers/pull to return 403, got %d", ssrfW.Code)
	}

	// 3. LAN Passcode + persistent IP Allowlist + Rate Limiting + Removal
	passForm := url.Values{
		"device_name":          {"Ark"},
		"port":                 {"8080"},
		"lan_enabled":          {"on"},
		"lan_passcode_enabled": {"on"},
		"lan_passcode":         {"4242"},
	}
	req = httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(passForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings/general returned %d", w.Code)
	}

	// Unauthenticated remote device redirected to /lan-auth
	remReq := httptest.NewRequest(http.MethodGet, "/library", nil)
	remReq.RemoteAddr = "192.168.1.77:54321"
	remW := httptest.NewRecorder()
	handler.ServeHTTP(remW, remReq)
	if remW.Code != http.StatusSeeOther || !strings.HasPrefix(remW.Header().Get("Location"), "/lan-auth") {
		t.Errorf("expected unauthenticated remote /library to redirect to /lan-auth, got %d -> %s", remW.Code, remW.Header().Get("Location"))
	}

	// Wrong PIN 5 times -> 6th attempt rate-limited (429)
	for attempt := 0; attempt < 6; attempt++ {
		badPin := httptest.NewRequest(http.MethodPost, "/lan-auth", strings.NewReader("passcode=0000&next=/library"))
		badPin.RemoteAddr = "192.168.1.88:54321"
		badPin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		badW := httptest.NewRecorder()
		handler.ServeHTTP(badW, badPin)
		if attempt < 5 && badW.Code != http.StatusUnauthorized {
			t.Errorf("attempt %d expected 401, got %d", attempt, badW.Code)
		}
		if attempt == 5 && badW.Code != http.StatusTooManyRequests {
			t.Errorf("attempt 6 expected 429 rate limit, got %d", badW.Code)
		}
	}

	// Correct PIN on 192.168.1.77 adds IP to allowlist -> subsequent requests succeed
	goodPin := httptest.NewRequest(http.MethodPost, "/lan-auth", strings.NewReader("passcode=4242&next=/library"))
	goodPin.RemoteAddr = "192.168.1.77:54321"
	goodPin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodW := httptest.NewRecorder()
	handler.ServeHTTP(goodW, goodPin)
	if goodW.Code != http.StatusSeeOther || goodW.Header().Get("Location") != "/library" {
		t.Fatalf("expected valid PIN to redirect to /library, got %d -> %s", goodW.Code, goodW.Header().Get("Location"))
	}
	remW = httptest.NewRecorder()
	handler.ServeHTTP(remW, remReq)
	if remW.Code != http.StatusOK {
		t.Errorf("expected allowlisted remote IP to access /library with 200, got %d", remW.Code)
	}

	// IPv4-mapped IPv6 RemoteAddr for the same IP must match the normalized allowlist entry
	v6MappedReq := httptest.NewRequest(http.MethodGet, "/library", nil)
	v6MappedReq.RemoteAddr = "[::ffff:192.168.1.77]:54321"
	v6MappedW := httptest.NewRecorder()
	handler.ServeHTTP(v6MappedW, v6MappedReq)
	if v6MappedW.Code != http.StatusOK {
		t.Errorf("expected IPv4-mapped IPv6 [::ffff:192.168.1.77] to match allowlist entry 192.168.1.77, got %d", v6MappedW.Code)
	}

	// Remove IP from allowlist -> blocked again
	rmReq := httptest.NewRequest(http.MethodPost, "/settings/lan-allowlist/remove", strings.NewReader("ip=192.168.1.77"))
	rmReq.RemoteAddr = "127.0.0.1:12345"
	rmReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rmW := httptest.NewRecorder()
	handler.ServeHTTP(rmW, rmReq)
	remW = httptest.NewRecorder()
	handler.ServeHTTP(remW, remReq)
	if remW.Code != http.StatusSeeOther {
		t.Errorf("expected removed IP to be redirected to /lan-auth again, got %d", remW.Code)
	}

	// 4. lan_enabled = false blocks all remote requests
	offForm := url.Values{"device_name": {"Ark"}, "port": {"8080"}}
	req = httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(offForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	remW = httptest.NewRecorder()
	handler.ServeHTTP(remW, remReq)
	if remW.Code != http.StatusForbidden {
		t.Errorf("expected lan_enabled=false to return 403 for remote IP, got %d", remW.Code)
	}

	// 5. Pass 2 security hardening checks
	// Re-enable LAN for endpoint-specific authorization tests
	onForm := url.Values{"device_name": {"Ark"}, "port": {"8080"}, "lan_enabled": {"on"}}
	req = httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(onForm.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(httptest.NewRecorder(), req)

	// 5a. Sec-Fetch-Site: cross-site rejected on local POST
	sfsReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader("device_name=Evil"))
	sfsReq.RemoteAddr = "127.0.0.1:12345"
	sfsReq.Header.Set("Sec-Fetch-Site", "cross-site")
	sfsReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sfsW := httptest.NewRecorder()
	handler.ServeHTTP(sfsW, sfsReq)
	if sfsW.Code != http.StatusForbidden {
		t.Errorf("expected Sec-Fetch-Site: cross-site local POST to return 403, got %d", sfsW.Code)
	}

	// Sec-Fetch-Site: same-origin with Origin: null (embedded webview form POST) must succeed
	sameOrigNullReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader("device_name=Ark&port=8080&lan_enabled=on"))
	sameOrigNullReq.RemoteAddr = "127.0.0.1:12345"
	sameOrigNullReq.Header.Set("Sec-Fetch-Site", "same-origin")
	sameOrigNullReq.Header.Set("Origin", "null")
	sameOrigNullReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sameOrigNullW := httptest.NewRecorder()
	handler.ServeHTTP(sameOrigNullW, sameOrigNullReq)
	if sameOrigNullW.Code != http.StatusSeeOther {
		t.Errorf("expected Sec-Fetch-Site: same-origin + Origin: null local POST to succeed (303), got %d", sameOrigNullW.Code)
	}

	// 5b. sanitizeLocalRedirect blocks backslash and control-char open redirects
	for _, bad := range []string{`/\evil.com`, `//evil.com`, "/foo\r\nLocation: https://evil.com", "https://evil.com"} {
		if got := sanitizeLocalRedirect(bad); got != "/system" {
			t.Errorf("sanitizeLocalRedirect(%q) = %q, want /system", bad, got)
		}
	}

	// 5c. Reflected XSS escaped in /a/<appID>/ not-running page
	xssReq := httptest.NewRequest(http.MethodGet, "/a/%3Cimg%20src=x%20onerror=alert(1)%3E/", nil)
	xssReq.RemoteAddr = "127.0.0.1:12345"
	xssW := httptest.NewRecorder()
	handler.ServeHTTP(xssW, xssReq)
	if strings.Contains(xssW.Body.String(), "<img src=x") {
		t.Errorf("expected /a/<id>/ error page to HTML-escape appID, got raw HTML: %s", xssW.Body.String())
	}

	// 5d. /media/ blocks directory listing and sandboxes active HTML/SVG files
	mediaDocsDir := filepath.Join(tmpDir, "media", "docs")
	_ = os.MkdirAll(mediaDocsDir, 0o755)
	_ = os.WriteFile(filepath.Join(mediaDocsDir, "untrusted.html"), []byte("<script>alert(1)</script>"), 0o644)
	dirReq := httptest.NewRequest(http.MethodGet, "/media/docs/", nil)
	dirReq.RemoteAddr = "127.0.0.1:12345"
	dirW := httptest.NewRecorder()
	handler.ServeHTTP(dirW, dirReq)
	if dirW.Code != http.StatusNotFound {
		t.Errorf("expected /media/docs/ directory listing to return 404, got %d", dirW.Code)
	}
	htmlReq := httptest.NewRequest(http.MethodGet, "/media/docs/untrusted.html", nil)
	htmlReq.RemoteAddr = "127.0.0.1:12345"
	htmlW := httptest.NewRecorder()
	handler.ServeHTTP(htmlW, htmlReq)
	if htmlW.Code != http.StatusOK || htmlW.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Errorf("expected /media/docs/untrusted.html to have CSP sandbox, got %d CSP=%q", htmlW.Code, htmlW.Header().Get("Content-Security-Policy"))
	}

	// 5e. Remote LAN blocked from admin/SSRF API endpoints
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/ai/test"},
		{http.MethodPost, "/api/ai/detect"},
		{http.MethodGet, "/api/update/check?repo=soap353/ARK"},
		{http.MethodGet, "/api/library/updates"},
		{http.MethodGet, "/api/storage/check-space"},
		{http.MethodPost, "/api/ai/sessions/pin"},
		{http.MethodGet, "/api/kiwix/catalog?feed_url=http://127.0.0.1:9999/opds"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.RemoteAddr = "192.168.1.99:55555"
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, r)
		if rw.Code != http.StatusForbidden {
			t.Errorf("expected remote %s %s to return 403, got %d", tc.method, tc.path, rw.Code)
		}
	}

	// 5f. /api/ai/test must NOT forward saved ai_api_key to a different ai_server_url
	var leakedAuth string
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer probeSrv.Close()
	_, _ = db.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('ai_server_url', 'http://127.0.0.1:11434'), ('ai_api_key', 'sk-super-secret')`)
	aiTestReq := httptest.NewRequest(http.MethodPost, "/api/ai/test", strings.NewReader(url.Values{"ai_server_url": {probeSrv.URL}}.Encode()))
	aiTestReq.RemoteAddr = "127.0.0.1:12345"
	aiTestReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(httptest.NewRecorder(), aiTestReq)
	if leakedAuth != "" {
		t.Errorf("expected /api/ai/test NOT to send saved ai_api_key to overridden URL, got Authorization=%q", leakedAuth)
	}

	// 5g. /api/maps/pins rejects out-of-range coordinates
	badPinReq := httptest.NewRequest(http.MethodPost, "/api/maps/pins", strings.NewReader("title=Bad&lat=999&lng=0&format=json"))
	badPinReq.RemoteAddr = "127.0.0.1:12345"
	badPinReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badPinW := httptest.NewRecorder()
	handler.ServeHTTP(badPinW, badPinReq)
	if badPinW.Code != http.StatusBadRequest {
		t.Errorf("expected out-of-range map pin lat=999 to return 400, got %d", badPinW.Code)
	}

	// 5h. Remote POST /api/reader/theme must not overwrite host SQLite setting
	_, _ = db.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('reader_theme', 'forest')`)
	remThemeReq := httptest.NewRequest(http.MethodPost, "/api/reader/theme", strings.NewReader(`{"theme":"dark"}`))
	remThemeReq.RemoteAddr = "192.168.1.99:55555"
	remThemeReq.Header.Set("Content-Type", "application/json")
	remThemeW := httptest.NewRecorder()
	handler.ServeHTTP(remThemeW, remThemeReq)
	if remThemeW.Code != http.StatusOK {
		t.Errorf("expected remote /api/reader/theme to return 200, got %d", remThemeW.Code)
	}
	if got := srv.getSavedReaderTheme(); got != "forest" {
		t.Errorf("expected remote /api/reader/theme not to mutate host DB setting, got %q", got)
	}

	// 5i. Restart-required redirect when changing port + Revoke All Devices
	portForm := url.Values{"device_name": {"Ark"}, "port": {"8081"}, "lan_enabled": {"on"}}
	portReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(portForm.Encode()))
	portReq.RemoteAddr = "127.0.0.1:12345"
	portReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	portW := httptest.NewRecorder()
	handler.ServeHTTP(portW, portReq)
	if portW.Code != http.StatusSeeOther || !strings.Contains(portW.Header().Get("Location"), "restart_required=1") {
		t.Errorf("expected changing port to redirect with restart_required=1, got %d -> %s", portW.Code, portW.Header().Get("Location"))
	}

	srv.addIPToAllowlist("192.168.1.51", "Phone")
	srv.addIPToAllowlist("192.168.1.52", "Tablet")
	clrReq := httptest.NewRequest(http.MethodPost, "/settings/lan-allowlist/clear", nil)
	clrReq.RemoteAddr = "127.0.0.1:12345"
	clrW := httptest.NewRecorder()
	handler.ServeHTTP(clrW, clrReq)
	if clrW.Code != http.StatusSeeOther || len(srv.listAllowlistEntries()) != 0 {
		t.Errorf("expected /settings/lan-allowlist/clear to empty allowlist, got %d len=%d", clrW.Code, len(srv.listAllowlistEntries()))
	}

	// 5j. Settings Color Palette saves ui_theme and renders <html ... data-theme="..."> across pages
	for _, tc := range []struct {
		submitted string
		want      string
	}{
		{"nightwatch", "nightwatch"},
		{"topo", "topo"},
		{"invalid-theme", "almanac"},
	} {
		themeForm := url.Values{
			"device_name": {"Ark"},
			"port":        {"8080"},
			"lan_enabled": {"on"},
			"ui_theme":    {tc.submitted},
		}
		tReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(themeForm.Encode()))
		tReq.RemoteAddr = "127.0.0.1:12345"
		tReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tW := httptest.NewRecorder()
		handler.ServeHTTP(tW, tReq)
		if tW.Code != http.StatusSeeOther {
			t.Fatalf("POST /settings/general ui_theme=%q returned %d", tc.submitted, tW.Code)
		}
		libReq := httptest.NewRequest(http.MethodGet, "/library", nil)
		libReq.RemoteAddr = "127.0.0.1:12345"
		libW := httptest.NewRecorder()
		handler.ServeHTTP(libW, libReq)
		if libW.Code != http.StatusOK || !strings.Contains(libW.Body.String(), `data-theme="`+tc.want+`"`) {
			t.Errorf("expected /library to render data-theme=%q for submitted %q, got %d", tc.want, tc.submitted, libW.Code)
		}
		if defIdx, useIdx := strings.Index(libW.Body.String(), "window.arkEscapeHTML = function"), strings.Index(libW.Body.String(), "</head>"); defIdx == -1 || useIdx == -1 || defIdx > useIdx {
			t.Errorf("expected window.arkEscapeHTML to be defined inside <head> before page scripts run")
		}
	}
}

func TestGlobalHomeSearchAndAutocorrect(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-search-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	dbPath := filepath.Join(tmpDir, "ark.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	// 1. Seed Library file with unique content that must NEVER be searched inside.
	docsDir := filepath.Join(tmpDir, "media", "docs")
	if err := os.MkdirAll(docsDir, 0755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "Emergency_First_Aid_Manual.txt"), []byte("ZEBRA_UNIQUE_BODY_CONTENT_9911\n"), 0644); err != nil {
		t.Fatalf("write lib file: %v", err)
	}

	// 2. Seed installed Map (.pmtiles) and Map Pin
	mapsDir := filepath.Join(tmpDir, "maps")
	if err := os.MkdirAll(mapsDir, 0755); err != nil {
		t.Fatalf("mkdir maps: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mapsDir, "north_cascades.pmtiles"), []byte("PMTiles"), 0644); err != nil {
		t.Fatalf("write pmtiles: %v", err)
	}
	srv.ensureMapMarkersTable()
	if _, err := srv.db.Exec(`INSERT INTO map_markers (id, title, lat, lng, category, note) VALUES ('pin-1', 'Base Camp Spring', 48.5, -121.2, 'water', 'clean mountain spring')`); err != nil {
		t.Fatalf("insert map pin: %v", err)
	}

	// 3. Seed Mesh Node
	srv.ensureMeshTables()
	if _, err := srv.db.Exec(`INSERT INTO mesh_nodes (node_id, short_name, long_name, hardware, protocol) VALUES ('!aabbccdd', 'ALPH', 'AlphaRelay Mountain', 'T-Beam', 'Meshtastic')`); err != nil {
		t.Fatalf("insert mesh node: %v", err)
	}

	// 4. Seed Bulletin entry
	srv.ensureLANDropTable()
	if _, err := srv.db.Exec(`INSERT INTO lan_posts (id, author, category, message) VALUES ('post-1', 'Alex', 'Resource', 'Generator spare parts available at shed')`); err != nil {
		t.Fatalf("insert bulletin post: %v", err)
	}

	// 5. Seed AI Chat session + first prompt
	if err := ai.EnsureChatSchema(t.Context(), srv.db); err != nil {
		t.Fatalf("EnsureChatSchema: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO ai_chat_sessions (id, title) VALUES ('sess-water', 'Water Filtration Methods')`); err != nil {
		t.Fatalf("insert chat session: %v", err)
	}
	if _, err := srv.db.Exec(`INSERT INTO ai_chat_messages (session_id, role, content) VALUES ('sess-water', 'user', 'How to purify creek water safely?')`); err != nil {
		t.Fatalf("insert chat message: %v", err)
	}

	// 6. Seed Drug Labels SQLite
	dlDir := filepath.Join(tmpDir, "druglabels")
	if err := os.MkdirAll(dlDir, 0755); err != nil {
		t.Fatalf("mkdir druglabels: %v", err)
	}
	dlDB, err := sql.Open("sqlite", filepath.Join(dlDir, "druglabels.db"))
	if err != nil {
		t.Fatalf("open druglabels db: %v", err)
	}
	if _, err := dlDB.Exec(`CREATE TABLE labels (id INTEGER PRIMARY KEY, brand_name TEXT, generic_name TEXT, imprint TEXT); INSERT INTO labels (brand_name, generic_name, imprint) VALUES ('Advil', 'Ibuprofen', 'ADVIL 200');`); err != nil {
		dlDB.Close()
		t.Fatalf("seed druglabels db: %v", err)
	}
	dlDB.Close()

	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes failed: %v", err)
	}

	querySearch := func(rawQ string, exact bool) (string, []GlobalSearchResult) {
		u := "/api/search?q=" + url.QueryEscape(rawQ)
		if exact {
			u += "&exact=1"
		}
		req := httptest.NewRequest(http.MethodGet, u, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", u, w.Code, w.Body.String())
		}
		var payload struct {
			Query          string               `json:"query"`
			CorrectedQuery string               `json:"corrected_query"`
			Results        []GlobalSearchResult `json:"results"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode %s JSON: %v", u, err)
		}
		return payload.CorrectedQuery, payload.Results
	}

	hasCat := func(res []GlobalSearchResult, cat, wantURLSub string) bool {
		for _, r := range res {
			if r.Category == cat && (wantURLSub == "" || strings.Contains(r.URL, wantURLSub)) {
				return true
			}
		}
		return false
	}

	// Home page embeds live search input and /api/search hook
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeW := httptest.NewRecorder()
	mux.ServeHTTP(homeW, homeReq)
	if homeW.Code != http.StatusOK || !strings.Contains(homeW.Body.String(), "home-search-input") || !strings.Contains(homeW.Body.String(), "/api/search") {
		t.Fatalf("expected home page to render live search UI (status=%d)", homeW.Code)
	}

	// Verify content inside library files is NEVER matched
	_, bodyHits := querySearch("ZEBRA_UNIQUE_BODY_CONTENT_9911", true)
	if len(bodyHits) != 0 {
		t.Errorf("expected library file body content to be excluded from search, got %+v", bodyHits)
	}

	// Verify all 8 subsystems match relevant queries and return valid local URLs
	cases := []struct {
		query   string
		cat     string
		urlSub  string
	}{
		{"First Aid", "Library", "/media/docs/Emergency_First_Aid_Manual.txt"},
		{"dosage", "Calculator", "/tools?calc=dosage"},
		{"cascades", "Map", "/maps?place=north_cascades"},
		{"Base Camp", "Map Pin", "/maps?lat="},
		{"aloe", "Remedy", "/field-guide?q="},
		{"AlphaRelay", "Mesh Node", "/mesh"},
		{"Generator", "Bulletin", "/lan-drop"},
		{"Filtration", "AI Chat", "/ask?session=sess-water"},
		{"Ibuprofen", "Drug Label", "/ask?q=Advil"},
	}
	for _, tc := range cases {
		_, hits := querySearch(tc.query, false)
		if !hasCat(hits, tc.cat, tc.urlSub) {
			t.Errorf("query %q expected category %q containing %q, got %+v", tc.query, tc.cat, tc.urlSub, hits)
		}
	}

	// Verify offline autocorrect fixes typos and &exact=1 disables it
	corr, corrHits := querySearch("ibuprofn", false)
	if corr != "ibuprofen" || !hasCat(corrHits, "Drug Label", "") {
		t.Errorf("expected typo 'ibuprofn' to autocorrect to 'ibuprofen' with Drug Label hit, got corrected=%q hits=%+v", corr, corrHits)
	}
	exactCorr, _ := querySearch("ibuprofn", true)
	if exactCorr != "" {
		t.Errorf("expected exact=1 to suppress autocorrect, got %q", exactCorr)
	}
}

func TestDownloadedListDeleteMapsAndCatalogCleanup(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-sys-del-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "ark.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
		CREATE TABLE usb_profiles (id TEXT PRIMARY KEY, name TEXT, description TEXT, config_json TEXT, created_at DATETIME);
		CREATE TABLE rag_documents (id TEXT PRIMARY KEY, source_type TEXT, source_path TEXT, title TEXT, indexed_pages INTEGER, qdrant_collection TEXT, indexed_at DATETIME);
		CREATE TABLE rag_chunks (doc_id TEXT, chunk_index INTEGER, text TEXT);
	`); err != nil {
		t.Fatalf("init schema: %v", err)
	}

	// Seed downloaded files + partial/metadata files that should be excluded from Downloaded Content.
	for _, sub := range []string{"zim", "zim/.icons", "maps", "media/docs", "druglabels"} {
		if err := os.MkdirAll(filepath.Join(tmpDir, filepath.FromSlash(sub)), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	_ = os.WriteFile(filepath.Join(tmpDir, "zim", "library.xml"), []byte("<library/>"), 0644)
	_ = os.WriteFile(filepath.Join(tmpDir, "zim", ".icons", "test.png"), []byte("png"), 0644)
	_ = os.WriteFile(filepath.Join(tmpDir, "maps", "partial.pmtiles.part"), []byte("partial"), 0644)
	mapFile := filepath.Join(tmpDir, "maps", "ireland.pmtiles")
	docFile := filepath.Join(tmpDir, "media", "docs", "field_notes.txt")
	dlFile := filepath.Join(tmpDir, "druglabels", "druglabels.db")
	for _, f := range []string{mapFile, docFile, dlFile} {
		if err := os.WriteFile(f, []byte("test-data"), 0644); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	getPage := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:12345"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	// 1. /get-content top action buttons removed & Kiwix direct-access buttons disable when installed
	gcBody := getPage("/get-content")
	if strings.Contains(gcBody, "Open Local ZIM Reader") || strings.Contains(gcBody, `href="/kiwix"`) {
		t.Errorf("expected Open Local ZIM Reader and /kiwix buttons removed from /get-content")
	}
	if !strings.Contains(gcBody, `disabled data-installed="1"`) {
		t.Errorf("expected Kiwix Library Direct Access downloaded buttons to be disabled")
	}

	// 2. /maps download cards omit street-level labels and country/region pills
	mapsBody := getPage("/maps")
	startGrid := strings.Index(mapsBody, `id="extract-grid"`)
	endGrid := strings.Index(mapsBody[startGrid:], `<script`)
	gridHTML := mapsBody[startGrid : startGrid+endGrid]
	if strings.Contains(gridHTML, "Street &amp; Building") || strings.Contains(gridHTML, "Street Detail") || strings.Contains(gridHTML, `class="badge"`) {
		t.Errorf("expected #extract-grid to exclude street-level labels and country/region badge pills")
	}
	if !strings.Contains(gridHTML, "<strong>United Kingdom</strong>") || !strings.Contains(gridHTML, "<strong>Alabama</strong>") || !strings.Contains(gridHTML, "Zoom 0&ndash;15") {
		t.Errorf("expected #extract-grid to include area name and Zoom 0-15 range")
	}
	if !strings.Contains(mapsBody, "ark-popup-delete-btn") || !strings.Contains(mapsBody, `title="Delete pin"`) {
		t.Errorf("expected /maps marker popup to include top-left minus delete button")
	}
	toolsBody := getPage("/tools")
	for _, wantTip := range []string{`title="Square Root"`, `title="Absolute Value"`, `title="Derivative"`, `title="Integral"`, `title="Combinations"`, `title="Theta"`} {
		if !strings.Contains(toolsBody, wantTip) {
			t.Errorf("expected /tools graphing keypad to include tooltip %s", wantTip)
		}
	}

	// 3. /system Downloaded Content list placed between Session Jobs and App Containers + confirmation dialog
	sysBody := getPage("/system")
	jobsIdx := strings.Index(sysBody, `id="recent-jobs-card"`)
	dlIdx := strings.Index(sysBody, `id="downloaded-files-card"`)
	ctIdx := strings.Index(sysBody, `<h2>App Containers</h2>`)
	if jobsIdx == -1 || dlIdx == -1 || ctIdx == -1 || !(jobsIdx < dlIdx && dlIdx < ctIdx) {
		t.Fatalf("expected #downloaded-files-card between #recent-jobs-card and App Containers (%d < %d < %d)", jobsIdx, dlIdx, ctIdx)
	}
	if !strings.Contains(sysBody, `id="system-delete-dialog"`) || !strings.Contains(sysBody, `id="downloaded-files-list"`) || !strings.Contains(sysBody, "overflow-y: auto") || !strings.Contains(sysBody, "ireland.pmtiles") || !strings.Contains(sysBody, "field_notes.txt") || !strings.Contains(sysBody, "druglabels.db") {
		t.Errorf("expected /system to render scrollable downloaded files list and delete confirmation dialog")
	}
	dlSection := sysBody[dlIdx:ctIdx]
	if !strings.Contains(dlSection, ">Maps<") || !strings.Contains(dlSection, ">Docs<") || !strings.Contains(dlSection, ">Drug Labels<") || strings.Contains(dlSection, `class="badge"`) {
		t.Errorf("expected plain-text media types (Maps, Docs, Drug Labels) without badge pills in #downloaded-files-card")
	}
	if strings.Contains(sysBody, "partial.pmtiles.part") || strings.Contains(sysBody, "library.xml") {
		t.Errorf("expected internal/partial files excluded from Downloaded Content list")
	}

	// Reject deleting non-content files (e.g. ark.db)
	badForm := url.Values{"rel_path": {"ark.db"}, "redirect": {"/system"}}
	badReq := httptest.NewRequest(http.MethodPost, "/api/library/delete", strings.NewReader(badForm.Encode()))
	badReq.RemoteAddr = "127.0.0.1:12345"
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badW := httptest.NewRecorder()
	mux.ServeHTTP(badW, badReq)
	if !strings.Contains(badW.Header().Get("Location"), "/system?err=") {
		t.Errorf("expected non-content deletion rejected cleanly, got Location=%q", badW.Header().Get("Location"))
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "ark.db")); err != nil {
		t.Errorf("expected ark.db to remain intact after rejected delete")
	}

	// Confirm deleting ireland.pmtiles succeeds and removes it from disk
	delForm := url.Values{"rel_path": {"maps/ireland.pmtiles"}, "redirect": {"/system"}}
	delReq := httptest.NewRequest(http.MethodPost, "/api/library/delete", strings.NewReader(delForm.Encode()))
	delReq.RemoteAddr = "127.0.0.1:12345"
	delReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	delW := httptest.NewRecorder()
	mux.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusSeeOther || !strings.Contains(delW.Header().Get("Location"), "/system?msg=") {
		t.Fatalf("expected 303 redirect to /system?msg=..., got %d (%q)", delW.Code, delW.Header().Get("Location"))
	}
	if _, err := os.Stat(mapFile); !os.IsNotExist(err) {
		t.Errorf("expected %s to be deleted from disk, stat err=%v", mapFile, err)
	}
}

func TestLANDropPreviewMarkdownAndCleanup(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-landrop-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "ark.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`); err != nil {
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

	// 1. Verify /lan-drop removed "Share on Wi-Fi / LAN:" and includes markdown + preview + permanent author hooks.
	req := httptest.NewRequest(http.MethodGet, "/lan-drop", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /lan-drop returned %d", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "Share on Wi-Fi / LAN:") || strings.Contains(body, "Active on LAN") {
		t.Errorf("expected Share on Wi-Fi / LAN and Active on LAN chip removed from /lan-drop")
	}
	for _, want := range []string{"/static/vendor/marked.min.js", "renderBulletinMarkdown", "loadLANDropPreview", "ark_lan_drop_author_locked"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /lan-drop to contain %q", want)
		}
	}

	// 2. Seed a 960x480 PNG file + text file in landrop and verify ?preview=1 downscales to 480x240 JPEG.
	ldDir := filepath.Join(tmpDir, "landrop")
	if err := os.MkdirAll(ldDir, 0755); err != nil {
		t.Fatalf("mkdir landrop: %v", err)
	}
	imgPath := filepath.Join(ldDir, "photo.png")
	f, err := os.Create(imgPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(f, image.NewRGBA(image.Rect(0, 0, 960, 480))); err != nil {
		f.Close()
		t.Fatalf("encode png: %v", err)
	}
	f.Close()
	if err := os.WriteFile(filepath.Join(ldDir, "note.txt"), []byte("hello"), 0644); err != nil {
		t.Fatalf("write txt: %v", err)
	}

	_, err = db.Exec(`INSERT INTO lan_posts (id, author, category, message, file_name, file_rel, file_size) VALUES ('p-img', 'Gabe', 'File', '**Bold** note', 'photo.png', 'photo.png', 1024), ('p-txt', 'Gabe', 'File', 'txt', 'note.txt', 'note.txt', 5)`)
	if err != nil {
		t.Fatalf("insert lan_posts: %v", err)
	}

	prevReq := httptest.NewRequest(http.MethodGet, "/api/lan-drop/file/p-img?preview=1", nil)
	prevReq.RemoteAddr = "127.0.0.1:12345"
	prevW := httptest.NewRecorder()
	mux.ServeHTTP(prevW, prevReq)
	if prevW.Code != http.StatusOK || prevW.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("expected 200 image/jpeg preview, got %d (%q)", prevW.Code, prevW.Header().Get("Content-Type"))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(prevW.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode preview jpeg config: %v", err)
	}
	if cfg.Width != 480 || cfg.Height != 240 {
		t.Errorf("expected downscaled 480x240 preview, got %dx%d", cfg.Width, cfg.Height)
	}

	txtReq := httptest.NewRequest(http.MethodGet, "/api/lan-drop/file/p-txt?preview=1", nil)
	txtReq.RemoteAddr = "127.0.0.1:12345"
	txtW := httptest.NewRecorder()
	mux.ServeHTTP(txtW, txtReq)
	if txtW.Code != http.StatusUnsupportedMediaType {
		t.Errorf("expected 415 for non-image preview, got %d", txtW.Code)
	}
}

func TestLANDropModerationPaginationAgeAndSystemIPs(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "ark-lan-mod-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "ark.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`); err != nil {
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
	handler := srv.WrapWithSecurity(mux)

	// 1. Remote client posts first time with name "Alice" -> permanently locks to Alice.
	postFrom := func(remoteAddr, author, msg string) *httptest.ResponseRecorder {
		form := url.Values{"author": {author}, "category": {"Note"}, "message": {msg}}
		req := httptest.NewRequest(http.MethodPost, "/api/lan-drop/post?ajax=1", strings.NewReader(form.Encode()))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	if w := postFrom("192.168.1.44:5000", "Alice", "First post"); w.Code != http.StatusOK {
		t.Fatalf("expected 200 for Alice first post, got %d: %s", w.Code, w.Body.String())
	}
	// Attempting to change name without host permission keeps "Alice".
	w2 := postFrom("192.168.1.44:5001", "Imposter", "Second post")
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"author":"Alice"`) {
		t.Fatalf("expected permanent author Alice enforced, got %d: %s", w2.Code, w2.Body.String())
	}

	// 2. Host renames 192.168.1.44 -> "Alicia" (updates existing posts too).
	renForm := url.Values{"ip": {"192.168.1.44"}, "name": {"Alicia"}}
	renReq := httptest.NewRequest(http.MethodPost, "/api/lan-drop/host/rename", strings.NewReader(renForm.Encode()))
	renReq.RemoteAddr = "127.0.0.1:12345"
	renReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	renW := httptest.NewRecorder()
	handler.ServeHTTP(renW, renReq)
	if renW.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 from host rename, got %d", renW.Code)
	}
	var authorCheck string
	_ = db.QueryRow(`SELECT author FROM lan_posts WHERE message = 'First post'`).Scan(&authorCheck)
	if authorCheck != "Alicia" {
		t.Errorf("expected existing post author updated to Alicia, got %q", authorCheck)
	}

	// 3. Host grants one-time rename -> client changes to "AliceV2" on next post, then locks again.
	allowForm := url.Values{"ip": {"192.168.1.44"}}
	allowReq := httptest.NewRequest(http.MethodPost, "/api/lan-drop/host/allow-rename", strings.NewReader(allowForm.Encode()))
	allowReq.RemoteAddr = "127.0.0.1:12345"
	allowReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(httptest.NewRecorder(), allowReq)

	w3 := postFrom("192.168.1.44:5002", "AliceV2", "Renamed post")
	if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), `"author":"AliceV2"`) {
		t.Fatalf("expected one-time rename to AliceV2, got %d: %s", w3.Code, w3.Body.String())
	}

	// 4. Host bans 192.168.1.44 -> posting fails with 403; unbanning restores posting.
	banForm := url.Values{"ip": {"192.168.1.44"}, "banned": {"1"}}
	banReq := httptest.NewRequest(http.MethodPost, "/api/lan-drop/host/ban", strings.NewReader(banForm.Encode()))
	banReq.RemoteAddr = "127.0.0.1:12345"
	banReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	handler.ServeHTTP(httptest.NewRecorder(), banReq)

	if wBanned := postFrom("192.168.1.44:5003", "AliceV2", "Blocked"); wBanned.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for banned IP, got %d", wBanned.Code)
	}

	// Remote IP cannot hit host-only moderation routes.
	remBanReq := httptest.NewRequest(http.MethodPost, "/api/lan-drop/host/ban", strings.NewReader(banForm.Encode()))
	remBanReq.RemoteAddr = "192.168.1.99:4444"
	remBanReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	remBanW := httptest.NewRecorder()
	handler.ServeHTTP(remBanW, remBanReq)
	if remBanW.Code != http.StatusForbidden {
		t.Errorf("expected 403 when remote client calls host endpoint, got %d", remBanW.Code)
	}

	// 5. Relative post age buckets (<2m=now, 2..59m=Xm ago, >59m=Xh ago, >24h=Xd ago) & downtime.
	now := time.Now()
	if got := formatPostAge(now.Add(-90*time.Second), now, system.DowntimeInfo{}); got != "now" {
		t.Errorf("expected <2m = now, got %q", got)
	}
	if got := formatPostAge(now.Add(-45*time.Minute), now, system.DowntimeInfo{}); got != "45m ago" {
		t.Errorf("expected 45m = 45m ago, got %q", got)
	}
	if got := formatPostAge(now.Add(-3*time.Hour), now, system.DowntimeInfo{}); got != "3h ago" {
		t.Errorf("expected 3h = 3h ago, got %q", got)
	}
	if got := formatPostAge(now.Add(-48*time.Hour), now, system.DowntimeInfo{}); got != "2d ago" {
		t.Errorf("expected 48h = 2d ago, got %q", got)
	}

	// 6. Verify /lan-drop HTML (host vs remote) and /system IP list + download search bar.
	hostLDReq := httptest.NewRequest(http.MethodGet, "/lan-drop", nil)
	hostLDReq.RemoteAddr = "127.0.0.1:12345"
	hostLDW := httptest.NewRecorder()
	handler.ServeHTTP(hostLDW, hostLDReq)
	hostLDBody := hostLDW.Body.String()
	for _, want := range []string{"(permanent)", `id="ld-pagination"`, `id="ld-host-controls"`, "PAGE_SIZE = 10"} {
		if !strings.Contains(hostLDBody, want) {
			t.Errorf("expected host /lan-drop to contain %q", want)
		}
	}
	if strings.Contains(hostLDBody, "(permanent once posted)") {
		t.Errorf("expected '(permanent once posted)' shortened to '(permanent)'")
	}

	remLDReq := httptest.NewRequest(http.MethodGet, "/lan-drop", nil)
	remLDReq.RemoteAddr = "192.168.1.99:4444"
	remLDW := httptest.NewRecorder()
	handler.ServeHTTP(remLDW, remLDReq)
	if strings.Contains(remLDW.Body.String(), `id="ld-host-controls"`) {
		t.Errorf("expected Host User Controls hidden from remote clients")
	}

	sysReq := httptest.NewRequest(http.MethodGet, "/system", nil)
	sysReq.RemoteAddr = "127.0.0.1:12345"
	sysW := httptest.NewRecorder()
	handler.ServeHTTP(sysW, sysReq)
	sysBody := sysW.Body.String()
	if !strings.Contains(sysBody, `id="connected-ips-card"`) || !strings.Contains(sysBody, "192.168.1.44 (AliceV2)") || !strings.Contains(sysBody, "192.168.1.99") {
		t.Errorf("expected /system Connected IPs card to show all IPs with chosen name in parentheses")
	}
	if displayClientIP("::1") == "::1" || displayClientIP("::ffff:192.168.1.5") != "192.168.1.5" {
		t.Errorf("expected displayClientIP to resolve ::1 to IPv4 and unwrap IPv4-mapped IPv6, got %q / %q", displayClientIP("::1"), displayClientIP("::ffff:192.168.1.5"))
	}
}

func TestPortSettingsRestartStripAndPanicRecovery(t *testing.T) {
	stripped := stripPortArgs([]string{"run", "-data-dir", "./data", "-port", "8080", "--port=9090", "-foreground"})
	want := []string{"run", "-data-dir", "./data", "-foreground"}
	if strings.Join(stripped, "|") != strings.Join(want, "|") {
		t.Fatalf("stripPortArgs mismatch: got %v want %v", stripped, want)
	}
	envStripped := stripEnvKey([]string{"PATH=/bin", "ARK_PORT=8080", "HOME=/root"}, "ARK_PORT")
	if strings.Join(envStripped, "|") != "PATH=/bin|HOME=/root" {
		t.Fatalf("stripEnvKey mismatch: got %v", envStripped)
	}

	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "ark.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	_, _ = db.Exec(`
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', bytes_downloaded INTEGER DEFAULT 0, total_bytes INTEGER DEFAULT 0, eta_seconds INTEGER DEFAULT 0, metadata TEXT DEFAULT '{}', created_at DATETIME, updated_at DATETIME, completed_at DATETIME);
		CREATE TABLE catalog_items (id TEXT PRIMARY KEY, title TEXT, category TEXT, language TEXT, size_bytes INTEGER, date TEXT, flavour TEXT, url TEXT, is_downloaded BOOLEAN, file_path TEXT, created_at DATETIME);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME);
	`)
	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Panic recovery middleware catches panics cleanly with 500
	panicHandler := srv.WrapWithSecurity(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}))
	pReq := httptest.NewRequest(http.MethodGet, "/boom", nil)
	pReq.RemoteAddr = "127.0.0.1:12345"
	pW := httptest.NewRecorder()
	panicHandler.ServeHTTP(pW, pReq)
	if pW.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 from recovered panic, got %d", pW.Code)
	}

	// Invalid port rejected by /settings/general
	mux := http.NewServeMux()
	_ = srv.RegisterRoutes(mux)
	badForm := url.Values{"device_name": {"Ark"}, "port": {"99999"}}
	badReq := httptest.NewRequest(http.MethodPost, "/settings/general", strings.NewReader(badForm.Encode()))
	badReq.RemoteAddr = "127.0.0.1:12345"
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badW := httptest.NewRecorder()
	mux.ServeHTTP(badW, badReq)
	if !strings.Contains(badW.Header().Get("Location"), "/settings?err=") {
		t.Errorf("expected invalid port rejected with /settings?err=..., got %q", badW.Header().Get("Location"))
	}

	// Verify Apps tab removed from sidebar, custom Docker tile/modal moved to Home, and redirect=/ supported
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeReq.RemoteAddr = "127.0.0.1:12345"
	homeW := httptest.NewRecorder()
	mux.ServeHTTP(homeW, homeReq)
	homeBody := homeW.Body.String()
	if strings.Contains(homeBody, `href="/apps"`) {
		t.Errorf("expected /apps sidebar tab and Manage Apps button removed from Home")
	}
	for _, want := range []string{`id="home-add-custom-app-tile"`, `id="custom-app-modal"`, `action="/api/apps/custom"`, `name="redirect" value="/"`} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("expected Home page to contain %q", want)
		}
	}

	appsReq := httptest.NewRequest(http.MethodGet, "/apps", nil)
	appsReq.RemoteAddr = "127.0.0.1:12345"
	appsW := httptest.NewRecorder()
	mux.ServeHTTP(appsW, appsReq)
	if appsW.Code != http.StatusNotFound {
		t.Errorf("expected /apps to return 404 after removal, got %d", appsW.Code)
	}

	custForm := url.Values{"name": {"Syncthing"}, "image": {"syncthing/syncthing:latest"}, "port": {"8384"}, "proxy_mode": {"path"}, "redirect": {"/"}}
	custReq := httptest.NewRequest(http.MethodPost, "/api/apps/custom", strings.NewReader(custForm.Encode()))
	custReq.RemoteAddr = "127.0.0.1:12345"
	custReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	custW := httptest.NewRecorder()
	mux.ServeHTTP(custW, custReq)
	if custW.Code != http.StatusSeeOther || !strings.HasPrefix(custW.Header().Get("Location"), "/?msg=") {
		t.Errorf("expected POST /api/apps/custom redirect=/ to redirect to /?msg=..., got %d (%q)", custW.Code, custW.Header().Get("Location"))
	}
}

func TestAdminIPsHostOnlyPeerDownloadAndAISettingsFix(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "admin_ip_test.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, _ = db.Exec(`CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT);`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	_ = srv.RegisterRoutes(mux)

	// 1. Non-admin remote IP cannot access /system or POST /settings/general, and GET /settings shows only client preferences
	{
		req := httptest.NewRequest(http.MethodGet, "/system", nil)
		req.RemoteAddr = "192.168.1.50:50000"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("expected non-admin remote /system to be 403, got %d", w.Code)
		}
		setReq := httptest.NewRequest(http.MethodGet, "/settings", nil)
		setReq.RemoteAddr = "192.168.1.50:50000"
		setW := httptest.NewRecorder()
		mux.ServeHTTP(setW, setReq)
		if setW.Code != http.StatusOK || !strings.Contains(setW.Body.String(), "This Device Settings") || strings.Contains(setW.Body.String(), `action="/settings/general"`) {
			t.Errorf("expected non-admin remote /settings to render client-only settings (status=%d)", setW.Code)
		}
	}
	libRemote := httptest.NewRequest(http.MethodGet, "/library", nil)
	libRemote.RemoteAddr = "192.168.1.50:50001"
	libRemoteW := httptest.NewRecorder()
	mux.ServeHTTP(libRemoteW, libRemote)
	if libRemoteW.Code != http.StatusOK || strings.Contains(libRemoteW.Body.String(), `id="peer-ctx-download"`) {
		t.Errorf("expected non-admin remote /library to hide peer-ctx-download button (status=%d)", libRemoteW.Code)
	}

	// 2. Host grants Admin access to 192.168.1.50
	grantForm := url.Values{"ip": {"192.168.1.50"}, "is_admin": {"1"}}
	grantReq := httptest.NewRequest(http.MethodPost, "/api/lan/clients/admin", strings.NewReader(grantForm.Encode()))
	grantReq.RemoteAddr = "127.0.0.1:12345"
	grantReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	grantW := httptest.NewRecorder()
	mux.ServeHTTP(grantW, grantReq)
	if grantW.Code != http.StatusSeeOther {
		t.Fatalf("expected host grant admin to return 303, got %d (%s)", grantW.Code, grantW.Body.String())
	}

	// 3. Admin IP can now access /system, /settings, and sees peer-ctx-download on /library,
	//    but does NOT see Shutdown/Updates/Grant Admin and is blocked from host-only endpoints.
	sysAdmin := httptest.NewRequest(http.MethodGet, "/system", nil)
	sysAdmin.RemoteAddr = "192.168.1.50:50002"
	sysAdminW := httptest.NewRecorder()
	mux.ServeHTTP(sysAdminW, sysAdmin)
	if sysAdminW.Code != http.StatusOK {
		t.Fatalf("expected admin IP /system to be 200, got %d", sysAdminW.Code)
	}
	if strings.Contains(sysAdminW.Body.String(), "/settings/shutdown") || strings.Contains(sysAdminW.Body.String(), "grant-admin-modal") {
		t.Errorf("expected admin IP /system to hide Shut Down and Grant Admin controls")
	}

	setAdmin := httptest.NewRequest(http.MethodGet, "/settings", nil)
	setAdmin.RemoteAddr = "192.168.1.50:50003"
	setAdminW := httptest.NewRecorder()
	mux.ServeHTTP(setAdminW, setAdmin)
	if setAdminW.Code != http.StatusOK {
		t.Fatalf("expected admin IP /settings to be 200, got %d", setAdminW.Code)
	}
	if strings.Contains(setAdminW.Body.String(), `id="updates"`) || strings.Contains(setAdminW.Body.String(), "/settings/restart") {
		t.Errorf("expected admin IP /settings to hide Updates & Restart controls")
	}
	if !strings.Contains(setAdminW.Body.String(), `id="ai_context_length_custom"`) || !strings.Contains(setAdminW.Body.String(), `disabled>`) {
		t.Errorf("expected /settings ai_context_length_custom to be disabled by default so HTML5 validation never blocks Save AI Settings")
	}

	libAdmin := httptest.NewRequest(http.MethodGet, "/library", nil)
	libAdmin.RemoteAddr = "192.168.1.50:50004"
	libAdminW := httptest.NewRecorder()
	mux.ServeHTTP(libAdminW, libAdmin)
	if libAdminW.Code != http.StatusOK || !strings.Contains(libAdminW.Body.String(), `id="peer-ctx-download"`) {
		t.Errorf("expected admin IP /library to show peer-ctx-download button (status=%d)", libAdminW.Code)
	}

	// Host-only endpoints must reject admin IP with 403
	for _, ep := range []string{"/settings/shutdown", "/settings/restart", "/settings/update", "/settings/update-github", "/settings/rollback", "/api/lan/clients/admin"} {
		req := httptest.NewRequest(http.MethodPost, ep, nil)
		req.RemoteAddr = "192.168.1.50:50005"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("expected host-only %s to return 403 for admin IP, got %d", ep, w.Code)
		}
	}

	// 4. Host revokes Admin access -> 192.168.1.50 is blocked from /system again
	revForm := url.Values{"ip": {"192.168.1.50"}, "is_admin": {"0"}}
	revReq := httptest.NewRequest(http.MethodPost, "/api/lan/clients/admin", strings.NewReader(revForm.Encode()))
	revReq.RemoteAddr = "127.0.0.1:12345"
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revW := httptest.NewRecorder()
	mux.ServeHTTP(revW, revReq)
	if revW.Code != http.StatusSeeOther {
		t.Fatalf("expected host revoke admin to return 303, got %d", revW.Code)
	}

	sysAfter := httptest.NewRequest(http.MethodGet, "/system", nil)
	sysAfter.RemoteAddr = "192.168.1.50:50006"
	sysAfterW := httptest.NewRecorder()
	mux.ServeHTTP(sysAfterW, sysAfter)
	if sysAfterW.Code != http.StatusForbidden {
		t.Errorf("expected revoked IP /system to be 403, got %d", sysAfterW.Code)
	}
}

func TestMeshUpgradesHistoryOutboxExportAndSidebar(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(tmpDir, "mesh_upgrades.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Layout includes /static/mesh-engine.js (with Mesh sidebar tab removed)
	homeReq := httptest.NewRequest(http.MethodGet, "/", nil)
	homeReq.RemoteAddr = "127.0.0.1:12345"
	homeW := httptest.NewRecorder()
	mux.ServeHTTP(homeW, homeReq)
	if !strings.Contains(homeW.Body.String(), `/static/mesh-engine.js`) {
		t.Errorf("expected Home layout to contain /static/mesh-engine.js")
	}
	if strings.Contains(homeW.Body.String(), `id="nav-mesh-badge"`) {
		t.Errorf("expected Mesh sidebar tab to be removed")
	}

	// 2. Post node with telemetry -> records node + history + GeoJSON
	nForm := url.Values{
		"node_id": {"!11223344"}, "short_name": {"OUT"}, "long_name": {"Outpost 1"},
		"protocol": {"meshtastic"}, "lat": {"44.1234"}, "lng": {"-72.5678"},
		"battery": {"88"}, "snr": {"6.5"}, "rssi": {"-92"}, "hops": {"1"}, "temp": {"19.5"},
	}
	nReq := httptest.NewRequest(http.MethodPost, "/api/mesh/node", strings.NewReader(nForm.Encode()))
	nReq.RemoteAddr = "127.0.0.1:12345"
	nReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	nW := httptest.NewRecorder()
	mux.ServeHTTP(nW, nReq)
	if nW.Code != http.StatusOK {
		t.Fatalf("POST /api/mesh/node status=%d: %s", nW.Code, nW.Body.String())
	}

	histW := httptest.NewRecorder()
	mux.ServeHTTP(histW, httptest.NewRequest(http.MethodGet, "/api/mesh/node/history?node_id=!11223344", nil))
	if histW.Code != http.StatusOK || !strings.Contains(histW.Body.String(), `"temp":19.5`) {
		t.Errorf("expected node history with temp 19.5, got %d: %s", histW.Code, histW.Body.String())
	}

	geoW := httptest.NewRecorder()
	mux.ServeHTTP(geoW, httptest.NewRequest(http.MethodGet, "/api/mesh/geojson", nil))
	if geoW.Code != http.StatusOK || !strings.Contains(geoW.Body.String(), "Outpost 1") {
		t.Errorf("expected /api/mesh/geojson to include Outpost 1, got %d: %s", geoW.Code, geoW.Body.String())
	}

	// 3. RX deduplication + unread count + mark-read
	rxForm := url.Values{
		"protocol": {"meshtastic"}, "direction": {"rx"}, "channel": {"0"},
		"from_id": {"!11223344"}, "from_name": {"Outpost 1"}, "to_id": {"^all"},
		"body": {"Supply drop arrived"}, "packet_id": {"999001"},
	}
	for i := 0; i < 2; i++ {
		rReq := httptest.NewRequest(http.MethodPost, "/api/mesh/message", strings.NewReader(rxForm.Encode()))
		rReq.RemoteAddr = "127.0.0.1:12345"
		rReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rW := httptest.NewRecorder()
		mux.ServeHTTP(rW, rReq)
		if i == 1 && !strings.Contains(rW.Body.String(), `"duplicate":true`) {
			t.Errorf("expected duplicate packet_id to be deduplicated, got %s", rW.Body.String())
		}
	}

	unrW := httptest.NewRecorder()
	mux.ServeHTTP(unrW, httptest.NewRequest(http.MethodGet, "/api/mesh/unread", nil))
	if !strings.Contains(unrW.Body.String(), `"unread":1`) {
		t.Errorf("expected unread=1, got %s", unrW.Body.String())
	}

	readReq := httptest.NewRequest(http.MethodPost, "/api/mesh/read", nil)
	readReq.RemoteAddr = "127.0.0.1:12345"
	readW := httptest.NewRecorder()
	mux.ServeHTTP(readW, readReq)
	if !strings.Contains(readW.Body.String(), `"unread":0`) {
		t.Errorf("expected unread=0 after mark read, got %s", readW.Body.String())
	}

	// 4. TX delivery ACK status update
	txForm := url.Values{
		"protocol": {"meshtastic"}, "direction": {"tx"}, "channel": {"0"},
		"from_id": {"!aabbccdd"}, "from_name": {"This Node"}, "to_id": {"!11223344"},
		"body": {"Copy that"}, "packet_id": {"777888"}, "status": {"sent"},
	}
	txReq := httptest.NewRequest(http.MethodPost, "/api/mesh/message", strings.NewReader(txForm.Encode()))
	txReq.RemoteAddr = "127.0.0.1:12345"
	txReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mux.ServeHTTP(httptest.NewRecorder(), txReq)

	ackForm := url.Values{"packet_id": {"777888"}, "status": {"acked"}}
	ackReq := httptest.NewRequest(http.MethodPost, "/api/mesh/message/status", strings.NewReader(ackForm.Encode()))
	ackReq.RemoteAddr = "127.0.0.1:12345"
	ackReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ackW := httptest.NewRecorder()
	mux.ServeHTTP(ackW, ackReq)
	if !strings.Contains(ackW.Body.String(), `"updated":1`) {
		t.Errorf("expected ACK status update=1, got %s", ackW.Body.String())
	}

	// 5. Admin IP remote send queue -> host outbox claim & ack
	_, _ = db.Exec(`INSERT INTO lan_clients (ip, is_admin) VALUES ('192.168.1.77', 1)`)
	sendForm := url.Values{"protocol": {"meshtastic"}, "channel": {"0"}, "to": {"^all"}, "body": {"Hello from tablet"}}
	sendReq := httptest.NewRequest(http.MethodPost, "/api/mesh/send", strings.NewReader(sendForm.Encode()))
	sendReq.RemoteAddr = "192.168.1.77:54321"
	sendReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	sendW := httptest.NewRecorder()
	mux.ServeHTTP(sendW, sendReq)
	if sendW.Code != http.StatusOK || !strings.Contains(sendW.Body.String(), `"ok":true`) {
		t.Fatalf("expected admin /api/mesh/send 200, got %d: %s", sendW.Code, sendW.Body.String())
	}

	// Admin IP cannot poll host-only outbox
	obAdminReq := httptest.NewRequest(http.MethodGet, "/api/mesh/outbox?connected=1", nil)
	obAdminReq.RemoteAddr = "192.168.1.77:54322"
	obAdminW := httptest.NewRecorder()
	mux.ServeHTTP(obAdminW, obAdminReq)
	if obAdminW.Code != http.StatusForbidden {
		t.Errorf("expected admin IP /api/mesh/outbox to return 403, got %d", obAdminW.Code)
	}

	// Host claims pending outbox item
	obHostReq := httptest.NewRequest(http.MethodGet, "/api/mesh/outbox?connected=1", nil)
	obHostReq.RemoteAddr = "127.0.0.1:12345"
	obHostW := httptest.NewRecorder()
	mux.ServeHTTP(obHostW, obHostReq)
	if obHostW.Code != http.StatusOK || !strings.Contains(obHostW.Body.String(), "Hello from tablet") {
		t.Errorf("expected host /api/mesh/outbox to claim queued message, got %d: %s", obHostW.Code, obHostW.Body.String())
	}

	// 6. CSV & GPX exports
	for _, expURL := range []string{"/api/mesh/export?kind=messages&format=csv", "/api/mesh/export?kind=nodes&format=gpx"} {
		eReq := httptest.NewRequest(http.MethodGet, expURL, nil)
		eReq.RemoteAddr = "127.0.0.1:12345"
		eW := httptest.NewRecorder()
		mux.ServeHTTP(eW, eReq)
		if eW.Code != http.StatusOK || eW.Body.Len() == 0 {
			t.Errorf("expected export %s to return 200 non-empty, got %d", expURL, eW.Code)
		}
	}
}

func TestMeshTracerouteTopologyAndLinkBudgetUI(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	srv, err := NewServer(db, t.TempDir())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. Record a Meshtastic multi-hop traceroute with outward + return SNRs
	mtForm := url.Values{
		"protocol":      {"meshtastic"},
		"from_id":       {"!aabbccdd"},
		"to_id":         {"!11223344"},
		"route_towards": {`["!55667788"]`},
		"snr_towards":   {`[6.5,-4.0]`},
		"route_back":    {`["!55667788"]`},
		"snr_back":      {`[5.0,8.25]`},
		"rtt_ms":        {"1420"},
	}
	mtReq := httptest.NewRequest(http.MethodPost, "/api/mesh/traceroute", strings.NewReader(mtForm.Encode()))
	mtReq.RemoteAddr = "127.0.0.1:12345"
	mtReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mtW := httptest.NewRecorder()
	mux.ServeHTTP(mtW, mtReq)
	if mtW.Code != http.StatusOK || !strings.Contains(mtW.Body.String(), `"rtt_ms":1420`) {
		t.Fatalf("expected 200 for Meshtastic traceroute, got %d: %s", mtW.Code, mtW.Body.String())
	}

	// 2. Record a MeshCore traceroute
	mcForm := url.Values{
		"protocol":      {"meshcore"},
		"from_id":       {"meshcore-self"},
		"to_id":         {"a1b2c3d4"},
		"route_towards": {`["#9F"]`},
		"snr_towards":   {`[4.5,1.25]`},
		"snr_back":      {`[3.0]`},
		"rtt_ms":        {"890"},
	}
	mcReq := httptest.NewRequest(http.MethodPost, "/api/mesh/traceroute", strings.NewReader(mcForm.Encode()))
	mcReq.RemoteAddr = "127.0.0.1:12345"
	mcReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	mcW := httptest.NewRecorder()
	mux.ServeHTTP(mcW, mcReq)
	if mcW.Code != http.StatusOK || !strings.Contains(mcW.Body.String(), `"protocol":"meshcore"`) {
		t.Fatalf("expected 200 for MeshCore traceroute, got %d: %s", mcW.Code, mcW.Body.String())
	}

	// 3. Query /api/mesh/traceroutes and verify both traces and topology edges are computed
	getW := httptest.NewRecorder()
	mux.ServeHTTP(getW, httptest.NewRequest(http.MethodGet, "/api/mesh/traceroutes?local_id=!aabbccdd", nil))
	if getW.Code != http.StatusOK {
		t.Fatalf("GET /api/mesh/traceroutes status=%d body=%s", getW.Code, getW.Body.String())
	}
	var resp struct {
		OK          bool                 `json:"ok"`
		Traceroutes []MeshTracerouteView `json:"traceroutes"`
		Edges       []MeshTopologyEdge   `json:"edges"`
	}
	if err := json.Unmarshal(getW.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode traceroutes response: %v", err)
	}
	if !resp.OK || len(resp.Traceroutes) != 2 {
		t.Fatalf("expected 2 traceroutes, got %+v", resp.Traceroutes)
	}
	var sawRelayEdge, sawBackEdge, sawMeshCoreEdge bool
	for _, e := range resp.Edges {
		if e.From == "!aabbccdd" && e.To == "!55667788" && e.Kind == "trace_fwd" && e.HasSNR && e.SNR == 6.5 {
			sawRelayEdge = true
		}
		if e.From == "!55667788" && e.To == "!aabbccdd" && e.Kind == "trace_back" && e.HasSNR && e.SNR == 8.25 {
			sawBackEdge = true
		}
		if e.From == "meshcore-self" && e.To == "#9F" && e.Protocol == "meshcore" {
			sawMeshCoreEdge = true
		}
	}
	if !sawRelayEdge || !sawBackEdge || !sawMeshCoreEdge {
		t.Errorf("missing expected topology edges (fwd=%v back=%v meshcore=%v): %+v", sawRelayEdge, sawBackEdge, sawMeshCoreEdge, resp.Edges)
	}

	// 4. Verify /mesh page renders topology graph offline without link budget card
	pageReq := httptest.NewRequest(http.MethodGet, "/mesh", nil)
	pageReq.RemoteAddr = "127.0.0.1:12345"
	pageW := httptest.NewRecorder()
	mux.ServeHTTP(pageW, pageReq)
	body := pageW.Body.String()
	for _, want := range []string{`id="mesh-topo-svg"`, `id="mesh-topo-card"`, `meshRunTraceroute()`} {
		if !strings.Contains(body, want) {
			t.Errorf("expected /mesh to contain %q", want)
		}
	}
	if strings.Contains(body, `id="mesh-linkbudget-card"`) {
		t.Errorf("expected /mesh not to contain removed linkbudget card")
	}
	for _, cdn := range []string{"cdn.jsdelivr.net", "unpkg.com", "cdnjs.cloudflare.com"} {
		if strings.Contains(body, cdn) {
			t.Errorf("unexpected external CDN reference %q in /mesh", cdn)
		}
	}
}

func TestMeshHardwareRolesAndMapHandoff(t *testing.T) {
	if got := meshHardwareName("HW#43"); got != "Heltec V3" {
		t.Errorf("meshHardwareName(HW#43) = %q, want Heltec V3", got)
	}
	if got := meshHardwareName("HW#9"); got != "RAK4631" {
		t.Errorf("meshHardwareName(HW#9) = %q, want RAK4631", got)
	}
	if got := meshHardwareName("HW#71"); got != "Seeed T1000-E" {
		t.Errorf("meshHardwareName(HW#71) = %q, want Seeed T1000-E", got)
	}
	if got := meshHardwareName("HW#95"); got != "Seeed Solar Node" {
		t.Errorf("meshHardwareName(HW#95) = %q, want Seeed Solar Node", got)
	}
	if got := meshRoleName("2"); got != "Router" {
		t.Errorf("meshRoleName(2) = %q, want Router", got)
	}
	if got := meshRoleName("0"); got != "Client" {
		t.Errorf("meshRoleName(0) = %q, want Client", got)
	}
	if got := meshRoleName("Companion"); got != "Companion" {
		t.Errorf("meshRoleName(Companion) = %q, want Companion", got)
	}

	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	srv, err := NewServer(db, t.TempDir())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	form := url.Values{
		"node_id": {"!11223344"}, "short_name": {"RLY"}, "long_name": {"Ridge Relay"},
		"hardware": {"HW#43"}, "role": {"2"}, "protocol": {"meshtastic"},
		"lat": {"37.7749"}, "lng": {"-122.4194"}, "snr": {"7.5"},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/mesh/node", strings.NewReader(form.Encode()))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("POST /api/mesh/node status=%d body=%s", w.Code, w.Body.String())
	}

	// Verify older cached last_heard from NodeDB does not overwrite a newer live last_heard,
	// and a newly synced cached node preserves its historical last_heard timestamp.
	oldTime := time.Now().Add(-3 * time.Hour).Truncate(time.Second)
	oldTS := fmt.Sprintf("%d", oldTime.Unix())
	for _, nid := range []string{"!11223344", "!99887766"} {
		f := url.Values{"node_id": {nid}, "long_name": {"Cached"}, "protocol": {"meshtastic"}, "last_heard": {oldTS}}
		r2 := httptest.NewRequest(http.MethodPost, "/api/mesh/node", strings.NewReader(f.Encode()))
		r2.RemoteAddr = "127.0.0.1:12345"
		r2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		mux.ServeHTTP(httptest.NewRecorder(), r2)
	}

	stW := httptest.NewRecorder()
	mux.ServeHTTP(stW, httptest.NewRequest(http.MethodGet, "/api/mesh/state", nil))
	if !strings.Contains(stW.Body.String(), `"hardware":"Heltec V3"`) || !strings.Contains(stW.Body.String(), `"role":"Router"`) {
		t.Errorf("expected translated hardware and role in /api/mesh/state, got %s", stW.Body.String())
	}
	if !strings.Contains(stW.Body.String(), oldTime.Format("2006-01-02")+"T"+oldTime.Format("15:04:05")) && !strings.Contains(stW.Body.String(), oldTime.Format(meshTimeLayout)) {
		t.Errorf("expected historical last_heard %q in /api/mesh/state, got %s", oldTime.Format(meshTimeLayout), stW.Body.String())
	}

	geoW := httptest.NewRecorder()
	mux.ServeHTTP(geoW, httptest.NewRequest(http.MethodGet, "/api/mesh/geojson", nil))
	if !strings.Contains(geoW.Body.String(), `"role":"Router"`) {
		t.Errorf("expected role in /api/mesh/geojson, got %s", geoW.Body.String())
	}

	meshReq := httptest.NewRequest(http.MethodGet, "/mesh", nil)
	meshReq.RemoteAddr = "127.0.0.1:12345"
	meshW := httptest.NewRecorder()
	mux.ServeHTTP(meshW, meshReq)
	meshBody := meshW.Body.String()
	for _, want := range []string{`href="/maps?focus=mesh"`, `<option value="role">Role</option>`, `<option value="hardware">Hardware</option>`, `get('dm')`} {
		if !strings.Contains(meshBody, want) {
			t.Errorf("expected /mesh HTML to contain %q", want)
		}
	}

	mapsW := httptest.NewRecorder()
	mux.ServeHTTP(mapsW, httptest.NewRequest(http.MethodGet, "/maps?focus=mesh", nil))
	mapsBody := mapsW.Body.String()
	for _, want := range []string{`flyToDensestMeshCluster`, `/mesh?dm=`, `p.role`} {
		if !strings.Contains(mapsBody, want) {
			t.Errorf("expected /maps HTML to contain %q", want)
		}
	}
}

func TestProceduralBackgroundSeedAndSidebarClientIP(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)
	_, _ = db.Exec(`CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME)`)

	srv1, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer 1: %v", err)
	}
	mux1 := http.NewServeMux()
	if err := srv1.RegisterRoutes(mux1); err != nil {
		t.Fatalf("RegisterRoutes 1: %v", err)
	}

	// 1. Seed persists across pages and reloads, SVGs & ark-bg.js are included, and client IP replaces Field Almanac
	reqHome := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHome.RemoteAddr = "192.168.1.77:51234"
	wHome := httptest.NewRecorder()
	mux1.ServeHTTP(wHome, reqHome)
	if wHome.Code != http.StatusOK {
		t.Fatalf("GET / expected 200, got %d", wHome.Code)
	}
	homeBody := wHome.Body.String()
	seedAttr := fmt.Sprintf(`data-bg-seed="%d"`, srv1.bgSeed.Load())
	for _, want := range []string{seedAttr, `id="ark-wood-grain-bg"`, `id="ark-sidebar-leaves-bg"`, `/static/ark-bg.js`, `<div class="brand-sub">192.168.1.77</div>`} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("expected / to contain %q", want)
		}
	}
	if strings.Contains(homeBody, `<div class="brand-sub">Field Almanac</div>`) {
		t.Errorf("expected Field Almanac subtitle to be replaced with client IP")
	}

	reqLib := httptest.NewRequest(http.MethodGet, "/library", nil)
	reqLib.RemoteAddr = "192.168.1.77:51235"
	wLib := httptest.NewRecorder()
	mux1.ServeHTTP(wLib, reqLib)
	if wLib.Code != http.StatusOK || !strings.Contains(wLib.Body.String(), seedAttr) {
		t.Errorf("expected /library to persist the exact same boot seed %s", seedAttr)
	}

	// 2. /static/ark-bg.js is embedded and served cleanly
	wJS := httptest.NewRecorder()
	mux1.ServeHTTP(wJS, httptest.NewRequest(http.MethodGet, "/static/ark-bg.js", nil))
	if wJS.Code != http.StatusOK || !strings.Contains(wJS.Body.String(), "data-bg-seed") {
		t.Errorf("expected /static/ark-bg.js 200, got %d", wJS.Code)
	}

	// 3. A new server start produces a fresh seed
	srv2, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer 2: %v", err)
	}
	if srv2.bgSeed.Load() == 0 || srv2.bgSeed.Load() == srv1.bgSeed.Load() {
		t.Errorf("expected fresh boot seed on restart, got srv1=%d srv2=%d", srv1.bgSeed.Load(), srv2.bgSeed.Load())
	}

	// 4. Library reader index (/read/zim/) does NOT load background art SVGs or ark-bg.js
	wZim := httptest.NewRecorder()
	mux1.ServeHTTP(wZim, httptest.NewRequest(http.MethodGet, "/read/zim/", nil))
	zimBody := wZim.Body.String()
	for _, forbid := range []string{`ark-wood-grain-bg`, `ark-sidebar-leaves-bg`, `ark-bg.js`} {
		if strings.Contains(zimBody, forbid) {
			t.Errorf("library reader /read/zim/ should NOT include %q", forbid)
		}
	}

	// 5. /tools includes new compact calculators (Battery Runtime, Ohm's Law, Fuel, Math) & 18-category Unit Converter
	wTools := httptest.NewRecorder()
	mux1.ServeHTTP(wTools, httptest.NewRequest(http.MethodGet, "/tools", nil))
	toolsBody := wTools.Body.String()
	for _, want := range []string{`id="tab-battery"`, `id="tab-ohms"`, `id="tab-fuel"`, `id="tab-math"`, `value="datarate"`, `value="torque"`, `value="cooking"`, `function calcBattery()`, `function calcWireGauge()`} {
		if wTools.Code != http.StatusOK || !strings.Contains(toolsBody, want) {
			t.Errorf("expected /tools (status=%d) to contain %q", wTools.Code, want)
		}
	}

	// 6. Standalone hub has Back button, /system has Restart Ark next to Shut Down Ark
	wHub := httptest.NewRecorder()
	mux1.ServeHTTP(wHub, httptest.NewRequest(http.MethodGet, "/standalone/offline.html", nil))
	if wHub.Code != http.StatusOK || !strings.Contains(wHub.Body.String(), `id="hub-back-btn"`) {
		t.Errorf("expected /standalone/offline.html to include Back button")
	}

	sysReq := httptest.NewRequest(http.MethodGet, "/system", nil)
	sysReq.RemoteAddr = "127.0.0.1:12345"
	wSys := httptest.NewRecorder()
	mux1.ServeHTTP(wSys, sysReq)
	if wSys.Code != http.StatusOK || !strings.Contains(wSys.Body.String(), `action="/settings/restart"`) || !strings.Contains(wSys.Body.String(), `Restart Ark`) {
		t.Errorf("expected /system to include Restart Ark button next to Shut Down Ark")
	}

	// 7. Remote CSRF blocks cross-origin POST and featureKeyForPath covers /media/, /api/zim/, /maps/tiles/
	secHandler := srv1.WrapWithSecurity(mux1)
	csrfRem := httptest.NewRequest(http.MethodPost, "/api/lan-drop/post", strings.NewReader("message=hi"))
	csrfRem.RemoteAddr = "192.168.1.77:51234"
	csrfRem.Host = "192.168.1.10:8080"
	csrfRem.Header.Set("Origin", "http://evil.example")
	csrfRem.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wCSRF := httptest.NewRecorder()
	secHandler.ServeHTTP(wCSRF, csrfRem)
	if wCSRF.Code != http.StatusForbidden {
		t.Errorf("expected remote cross-origin POST to be rejected with 403, got %d", wCSRF.Code)
	}
	if featureKeyForPath("/media/a.pdf") != "library" || featureKeyForPath("/api/zim/suggest") != "library" || featureKeyForPath("/maps/tiles/0/0/0.mvt") != "maps" {
		t.Errorf("expected featureKeyForPath to cover /media/, /api/zim/, and /maps/tiles/")
	}

	// 8. Stopped port-proxied apps link directly to their port (browser native site-not-found) and /a/<id>/ returns plain 404 without "App Not Active"
	if got := resolveAppOpenURL(&apps.AppManifest{ID: "convertx", Port: 3000, Proxy: "port"}, 3000, "stopped"); got != "http://localhost:3000/" {
		t.Errorf("expected stopped port app open URL to be http://localhost:3000/, got %q", got)
	}
	wApp := httptest.NewRecorder()
	mux1.ServeHTTP(wApp, httptest.NewRequest(http.MethodGet, "/a/convertx/", nil))
	if wApp.Code != http.StatusNotFound || strings.Contains(wApp.Body.String(), "App Not Active") {
		t.Errorf("expected GET /a/convertx/ to return plain 404 without App Not Active, got %d (%q)", wApp.Code, wApp.Body.String())
	}

	// 9. /field-guide serves expanded medically-sourced emergency flow maps & risk disclaimers
	wFG := httptest.NewRecorder()
	mux1.ServeHTTP(wFG, httptest.NewRequest(http.MethodGet, "/field-guide", nil))
	fgBody := wFG.Body.String()
	for _, want := range []string{
		`id="triage-select"`, `id="triage-source-note"`,
		`choking:`, `anaphylaxis:`, `overdose:`, `drowning:`, `stroke:`,
		`heart:`, `seizure:`, `diabetic:`, `poison:`, `fracture:`,
		`concussion:`, `eye:`, `frostbite:`, `bites:`,
		`Ribs may crack or break during effective CPR`,
		`Tightening causes severe pain and prolonged use risks limb tissue or nerve damage`,
		`avoid accidental self-injection`,
		`water hotter than 108°F / 42°C can burn numb skin`,
		`triage-choice-btn`,
		`triage-tutorial`,
		`How to Apply a Tourniquet`,
		`How to Perform CPR & Use an AED`,
	} {
		if wFG.Code != http.StatusOK || !strings.Contains(fgBody, want) {
			t.Errorf("expected /field-guide (status=%d) to contain %q", wFG.Code, want)
		}
	}
}

func TestZIMSearchRankingPaginationAndStreamingIndex(t *testing.T) {
	candidates := []zimTitleRecord{
		{ns: 'C', url: "Safire", title: "Safire"},
		{ns: 'C', url: "Forest_fire", title: "Forest fire"},
		{ns: 'C', url: "Firearm", title: "Firearm"},
		{ns: 'C', url: "Fire_alarm", title: "Fire alarm"},
		{ns: 'C', url: "Fire", title: "Fire"},
	}
	page1, total := rankZIMTitleMatchesPage(candidates, "fire", []string{"fire"}, 0, 3)
	if total != 5 || len(page1) != 3 {
		t.Fatalf("expected total=5 len(page1)=3, got total=%d len=%d", total, len(page1))
	}
	want1 := []string{"Fire", "Fire alarm", "Firearm"}
	for i, w := range want1 {
		if page1[i].title != w {
			t.Errorf("page1[%d]: want %q, got %q", i, w, page1[i].title)
		}
	}
	page2, total2 := rankZIMTitleMatchesPage(candidates, "fire", []string{"fire"}, 3, 3)
	if total2 != 5 || len(page2) != 2 || page2[0].title != "Forest fire" || page2[1].title != "Safire" {
		t.Fatalf("expected page2=[Forest fire, Safire] total=5, got %+v total=%d", page2, total2)
	}

	// Verify streaming scan over a .titles sidecar file finds all matches regardless of position
	tmp := t.TempDir()
	idxPath := filepath.Join(tmp, "wiki.titles")
	content := "#ark-zim-titles-v1\t100\t12345\tC\n" +
		"drinking water\tDrinking water\t\n" +
		"water\tWater\t\n" +
		"saltwater\tSaltwater\t\n" +
		"water supply\tWater supply\t\n"
	if err := os.WriteFile(idxPath, []byte(content), 0644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	arc := &zimArchive{flatTitleFile: idxPath, flatTitleNS: 'C', flatTitlesBuilt: true}
	hits, tot := arc.searchFlatTitlesLocked("water", []string{"water"}, 0, 10)
	if tot != 4 || len(hits) != 4 {
		t.Fatalf("expected 4 streaming hits, got tot=%d hits=%+v", tot, hits)
	}
	wantOrder := []string{"Water", "Water supply", "Drinking water", "Saltwater"}
	for i, w := range wantOrder {
		if hits[i].title != w {
			t.Errorf("streaming[%d]: want %q, got %q", i, w, hits[i].title)
		}
	}
}

func TestNetworkScannerAskSettingsAndFeedUpgrades(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`)
	_, _ = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT, progress REAL, progress_msg TEXT, metadata TEXT, error TEXT, created_at DATETIME, updated_at DATETIME)`)
	_, _ = db.Exec(`CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT, status TEXT, port INTEGER, proxy_mode TEXT, auto_start BOOLEAN, created_at DATETIME, updated_at DATETIME)`)
	_, _ = db.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES ('ai_server_url', 'http://127.0.0.1:11434'), ('ai_api_key', 'sk-host-secret-999'), ('ai_chat_model', 'llama3.2')`)

	srv, err := NewServer(db, tmpDir)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}

	// 1. /network renders and /standalone/network.html exports cleanly
	wNet := httptest.NewRecorder()
	reqNet := httptest.NewRequest(http.MethodGet, "/network", nil)
	reqNet.RemoteAddr = "127.0.0.1:50000"
	mux.ServeHTTP(wNet, reqNet)
	if wNet.Code != http.StatusOK || !strings.Contains(wNet.Body.String(), "Network Scanner") || !strings.Contains(wNet.Body.String(), "ncCalcSubnet") {
		t.Fatalf("expected /network 200 with Network Scanner, got %d", wNet.Code)
	}

	wSt := httptest.NewRecorder()
	mux.ServeHTTP(wSt, httptest.NewRequest(http.MethodGet, "/standalone/network.html", nil))
	if wSt.Code != http.StatusOK || !strings.Contains(wSt.Body.String(), "window.ARK_STANDALONE = true") {
		t.Fatalf("expected /standalone/network.html 200 standalone bundle, got %d", wSt.Code)
	}

	// 2. /api/network/scan blocks remote LAN clients (403) and public IPs (400), allows private loopback host inspect
	remScan := httptest.NewRequest(http.MethodPost, "/api/network/scan", strings.NewReader(`{"cidr":"192.168.1.0/24"}`))
	remScan.RemoteAddr = "192.168.1.55:51000"
	wRem := httptest.NewRecorder()
	mux.ServeHTTP(wRem, remScan)
	if wRem.Code != http.StatusForbidden {
		t.Errorf("expected remote /api/network/scan to be 403, got %d", wRem.Code)
	}

	pubScan := httptest.NewRequest(http.MethodPost, "/api/network/scan", strings.NewReader(`{"cidr":"8.8.8.8/32"}`))
	pubScan.RemoteAddr = "127.0.0.1:51001"
	wPub := httptest.NewRecorder()
	mux.ServeHTTP(wPub, pubScan)
	if wPub.Code != http.StatusBadRequest {
		t.Errorf("expected public IP /api/network/scan to be 400, got %d", wPub.Code)
	}

	locHost := httptest.NewRequest(http.MethodPost, "/api/network/host", strings.NewReader(`{"ip":"127.0.0.1","ports":"80"}`))
	locHost.RemoteAddr = "127.0.0.1:51002"
	wHost := httptest.NewRecorder()
	mux.ServeHTTP(wHost, locHost)
	if wHost.Code != http.StatusOK || !strings.Contains(wHost.Body.String(), `"ok":true`) {
		t.Errorf("expected local /api/network/host 200 ok, got %d %s", wHost.Code, wHost.Body.String())
	}

	// 3. Remote client on /ask sees client-side AI Settings + thinking bar, never leaks host API key or host form
	askReq := httptest.NewRequest(http.MethodGet, "/ask", nil)
	askReq.RemoteAddr = "192.168.1.88:52000"
	wAsk := httptest.NewRecorder()
	mux.ServeHTTP(wAsk, askReq)
	askBody := wAsk.Body.String()
	for _, want := range []string{`id="ai-settings"`, `id="ask_client_model"`, `id="ask_client_ctx"`, `ai-think-bar`} {
		if wAsk.Code != http.StatusOK || !strings.Contains(askBody, want) {
			t.Errorf("expected remote /ask (status=%d) to contain %q", wAsk.Code, want)
		}
	}
	for _, leak := range []string{`sk-host-secret-999`, `action="/settings/ai"`, `http://127.0.0.1:11434`} {
		if strings.Contains(askBody, leak) {
			t.Errorf("remote /ask must NOT leak host secret/config %q", leak)
		}
	}

	// 4. /lan-drop renders collapsible Online panel + 250MB auto-preview + compact download button
	ldReq := httptest.NewRequest(http.MethodGet, "/lan-drop", nil)
	ldReq.RemoteAddr = "192.168.1.88:52001"
	wLD := httptest.NewRecorder()
	mux.ServeHTTP(wLD, ldReq)
	ldBody := wLD.Body.String()
	for _, want := range []string{`id="ld-online-panel"`, `Online (`, `AUTO_PREVIEW_MAX_BYTES`, `preload="metadata"`, `ld-dl-btn`} {
		if wLD.Code != http.StatusOK || !strings.Contains(ldBody, want) {
			t.Errorf("expected /lan-drop (status=%d) to contain %q", wLD.Code, want)
		}
	}

	// 5. Network Scanner overhaul: no Host Native Scanner badge, no Single-Host Port Inspector, has dual-thumb slider & legend
	netBody := wNet.Body.String()
	for _, forbid := range []string{"Host Native Scanner", "Single-Host Port Inspector"} {
		if strings.Contains(netBody, forbid) {
			t.Errorf("/network should NOT contain removed UI text %q", forbid)
		}
	}
	for _, want := range []string{`id="ns-scan-btn"`, `id="ns-current-host"`, `id="ns-port-min"`, `id="ns-port-max"`, `ns-legend`, `Bonjour / mDNS`, `Scanning Device`} {
		if !strings.Contains(netBody, want) {
			t.Errorf("/network missing expected element %q", want)
		}
	}

	// 6. SSE portscan stream blocks public IP & remote clients
	wPSPub := httptest.NewRecorder()
	reqPSPub := httptest.NewRequest(http.MethodGet, "/api/network/portscan-stream?ip=1.1.1.1&start=1&end=10", nil)
	reqPSPub.RemoteAddr = "127.0.0.1:53000"
	mux.ServeHTTP(wPSPub, reqPSPub)
	if wPSPub.Code != http.StatusBadRequest {
		t.Errorf("expected public IP portscan-stream 400, got %d", wPSPub.Code)
	}
	wPSRem := httptest.NewRecorder()
	reqPSRem := httptest.NewRequest(http.MethodGet, "/api/network/portscan-stream?ip=127.0.0.1&start=1&end=10", nil)
	reqPSRem.RemoteAddr = "192.168.1.99:53001"
	mux.ServeHTTP(wPSRem, reqPSRem)
	if wPSRem.Code != http.StatusForbidden {
		t.Errorf("expected remote portscan-stream 403, got %d", wPSRem.Code)
	}

	// 7. Custom Hosted Website creation, file edit, path-traversal guard, and UI buttons on / and /apps
	siteForm := url.Values{
		"name":       {"Camp Info"},
		"template":   {"landing"},
		"proxy_mode": {"path"},
		"redirect":   {"/apps"},
	}
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/sites/create", strings.NewReader(siteForm.Encode()))
	reqCreate.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqCreate.RemoteAddr = "127.0.0.1:53010"
	wCreate := httptest.NewRecorder()
	mux.ServeHTTP(wCreate, reqCreate)
	if wCreate.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 on /api/sites/create, got %d", wCreate.Code)
	}

	// Verify path traversal is rejected on /api/sites/file
	reqTrav := httptest.NewRequest(http.MethodGet, "/api/sites/file?id=site-camp-info&path=../secret.txt", nil)
	reqTrav.RemoteAddr = "127.0.0.1:53011"
	wTrav := httptest.NewRecorder()
	mux.ServeHTTP(wTrav, reqTrav)
	if wTrav.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for site path traversal, got %d", wTrav.Code)
	}

	// Verify /api/sites/files returns index.html, style.css, app.js
	reqFiles := httptest.NewRequest(http.MethodGet, "/api/sites/files?id=site-camp-info", nil)
	reqFiles.RemoteAddr = "127.0.0.1:53012"
	wFiles := httptest.NewRecorder()
	mux.ServeHTTP(wFiles, reqFiles)
	if wFiles.Code != http.StatusOK || !strings.Contains(wFiles.Body.String(), "index.html") || !strings.Contains(wFiles.Body.String(), "style.css") {
		t.Errorf("expected /api/sites/files 200 with starter files, got %d %s", wFiles.Code, wFiles.Body.String())
	}

	// Verify Home has top-center Host Website tab, right-click Change Port option, and dedicated /sites/<id> editor page
	reqHome := httptest.NewRequest(http.MethodGet, "/", nil)
	reqHome.RemoteAddr = "127.0.0.1:53013"
	wHome := httptest.NewRecorder()
	mux.ServeHTTP(wHome, reqHome)
	homeBody := wHome.Body.String()
	for _, want := range []string{`id="cam-tab-site"`, `action="/api/sites/create"`, `id="app-ctx-port"`, `id="change-port-modal"`, `site-camp-info`} {
		if !strings.Contains(homeBody, want) {
			t.Errorf("expected Home page to contain %q", want)
		}
	}

	// Dedicated /sites/<id> IDE page renders cleanly with offline Ace Editor
	reqEditor := httptest.NewRequest(http.MethodGet, "/sites/site-camp-info", nil)
	reqEditor.RemoteAddr = "127.0.0.1:53014"
	wEditor := httptest.NewRecorder()
	mux.ServeHTTP(wEditor, reqEditor)
	editorBody := wEditor.Body.String()
	for _, want := range []string{`id="se-ace-editor"`, `/static/vendor/ace/ace.js`, `/static/vendor/ace/ext-language_tools.js`, `id="se-preview-frame"`, `id="se-port-modal"`, `Camp Info`} {
		if wEditor.Code != http.StatusOK || !strings.Contains(editorBody, want) {
			t.Errorf("expected /sites/site-camp-info to return 200 containing %q (got %d)", want, wEditor.Code)
		}
	}
	for _, asset := range []string{"/static/vendor/ace/ace.js", "/static/vendor/ace/worker-javascript.js", "/static/vendor/ace/mode-html.js"} {
		wAsset := httptest.NewRecorder()
		mux.ServeHTTP(wAsset, httptest.NewRequest(http.MethodGet, asset, nil))
		if wAsset.Code != http.StatusOK || wAsset.Body.Len() == 0 {
			t.Errorf("expected vendored Ace asset %s to return 200 non-empty, got %d (%d bytes)", asset, wAsset.Code, wAsset.Body.Len())
		}
	}

	// File rename works & blocks traversal
	reqRen := httptest.NewRequest(http.MethodPost, "/api/sites/rename-file", strings.NewReader(`{"id":"site-camp-info","from":"app.js","to":"main.js"}`))
	reqRen.Header.Set("Content-Type", "application/json")
	reqRen.RemoteAddr = "127.0.0.1:53015"
	wRen := httptest.NewRecorder()
	mux.ServeHTTP(wRen, reqRen)
	if wRen.Code != http.StatusOK || !strings.Contains(wRen.Body.String(), `"to":"main.js"`) {
		t.Errorf("expected /api/sites/rename-file 200, got %d %s", wRen.Code, wRen.Body.String())
	}
	reqRenBad := httptest.NewRequest(http.MethodPost, "/api/sites/rename-file", strings.NewReader(`{"id":"site-camp-info","from":"main.js","to":"../escape.js"}`))
	reqRenBad.Header.Set("Content-Type", "application/json")
	reqRenBad.RemoteAddr = "127.0.0.1:53015"
	wRenBad := httptest.NewRecorder()
	mux.ServeHTTP(wRenBad, reqRenBad)
	if wRenBad.Code != http.StatusBadRequest {
		t.Errorf("expected 400 on rename path traversal, got %d", wRenBad.Code)
	}

	// Change Port API: valid port, conflict with Ark 8080, invalid range, reset to Auto (0), and remote 403
	reqPortOK := httptest.NewRequest(http.MethodPost, "/api/apps/port", strings.NewReader(`{"id":"site-camp-info","port":8125}`))
	reqPortOK.Header.Set("Content-Type", "application/json")
	reqPortOK.RemoteAddr = "127.0.0.1:53016"
	wPortOK := httptest.NewRecorder()
	mux.ServeHTTP(wPortOK, reqPortOK)
	if wPortOK.Code != http.StatusOK || !strings.Contains(wPortOK.Body.String(), `"port":8125`) || !strings.Contains(wPortOK.Body.String(), `"proxy_mode":"port"`) {
		t.Errorf("expected /api/apps/port 8125 to succeed, got %d %s", wPortOK.Code, wPortOK.Body.String())
	}
	reqPortConflict := httptest.NewRequest(http.MethodPost, "/api/apps/port", strings.NewReader(`{"id":"site-camp-info","port":8080}`))
	reqPortConflict.Header.Set("Content-Type", "application/json")
	reqPortConflict.RemoteAddr = "127.0.0.1:53016"
	wPortConflict := httptest.NewRecorder()
	mux.ServeHTTP(wPortConflict, reqPortConflict)
	if wPortConflict.Code != http.StatusConflict {
		t.Errorf("expected 409 when changing port to Ark's own 8080, got %d", wPortConflict.Code)
	}
	reqPortBad := httptest.NewRequest(http.MethodPost, "/api/apps/port", strings.NewReader(`{"id":"site-camp-info","port":80}`))
	reqPortBad.Header.Set("Content-Type", "application/json")
	reqPortBad.RemoteAddr = "127.0.0.1:53016"
	wPortBad := httptest.NewRecorder()
	mux.ServeHTTP(wPortBad, reqPortBad)
	if wPortBad.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for privileged port 80, got %d", wPortBad.Code)
	}
	reqPortRemote := httptest.NewRequest(http.MethodPost, "/api/apps/port", strings.NewReader(`{"id":"site-camp-info","port":8126}`))
	reqPortRemote.Header.Set("Content-Type", "application/json")
	reqPortRemote.RemoteAddr = "192.168.1.99:53016"
	wPortRemote := httptest.NewRecorder()
	mux.ServeHTTP(wPortRemote, reqPortRemote)
	if wPortRemote.Code != http.StatusForbidden {
		t.Errorf("expected 403 for remote /api/apps/port, got %d", wPortRemote.Code)
	}

	// 8. NOMAD / Kiwix / OPDS peer discovery & SSRF guard
	kiwixMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/catalog/v2/entries") {
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><feed><title>Local Kiwix Hub</title><entry><title>Wikipedia Survival</title><summary>Offline wiki</summary><updated>2026-10-01T00:00:00Z</updated><link rel="text/html" type="text/html" href="/content/wiki_survival/"/></entry></feed>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer kiwixMock.Close()

	nomadMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer nomadMock.Close()

	if view, ok := srv.probeAnyPeerHub(context.Background(), kiwixMock.URL); !ok || view.PeerType != "kiwix" || len(view.Items) != 1 || view.Items[0].Title != "Wikipedia Survival" {
		t.Errorf("expected Kiwix OPDS peer discovery to succeed, got ok=%v view=%+v", ok, view)
	}
	if view, ok := srv.probeAnyPeerHub(context.Background(), nomadMock.URL); !ok || view.PeerType != "nomad" {
		t.Errorf("expected NOMAD peer discovery to succeed, got ok=%v view=%+v", ok, view)
	}
	if isPrivatePeerURL("http://169.254.169.254/latest/meta-data") || isPrivatePeerURL("http://8.8.8.8:8080") {
		t.Errorf("expected cloud metadata and public IPs to be rejected by isPrivatePeerURL")
	}
}
