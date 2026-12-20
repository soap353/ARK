package web

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"ark/internal/apps"
	"ark/internal/storage"
	"ark/internal/update"
	"ark/internal/usb"
)

func TestResolveExecutablePath(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "ark.exe")
	oldBin := active + ".old"
	if err := os.WriteFile(active, []byte("new"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldBin, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}

	if got := update.ResolveExecutablePath(oldBin); got != active {
		t.Fatalf("expected .old to resolve to active %q, got %q", active, got)
	}
	if got := update.ResolveExecutablePath(active + " (deleted)"); got != active {
		t.Fatalf("expected (deleted) to resolve to active %q, got %q", active, got)
	}
	missing := filepath.Join(dir, "missing.exe")
	if got := update.ResolveExecutablePath(missing + ".old"); got != missing+".old" {
		t.Fatalf("expected missing base to keep original path, got %q", got)
	}
}

func TestIsValidRepoRejectsInjection(t *testing.T) {
	valid := []string{"soap353/ARK", "owner-1/repo_2.0", "a/b"}
	for _, r := range valid {
		if !update.IsValidRepo(r) {
			t.Errorf("expected valid repo %q", r)
		}
	}
	invalid := []string{
		"",
		"../etc/passwd",
		"owner/repo/extra",
		"owner/repo?foo=bar",
		"owner/repo#frag",
		"owner/repo\\evil",
		"owner only",
		"owner/",
		"/repo",
		"owner/..repo",
	}
	for _, r := range invalid {
		if update.IsValidRepo(r) {
			t.Errorf("expected invalid repo %q to be rejected", r)
		}
	}
}

func TestAppIDAndManifestPathTraversal(t *testing.T) {
	dir := t.TempDir()
	badIDs := []string{"", "../evil", "..\\evil", "a/b", "foo.bar", "foo%2fbar"}
	for _, id := range badIDs {
		if apps.IsValidAppID(id) {
			t.Errorf("expected invalid app ID %q", id)
		}
		if _, err := apps.LoadCustomManifest(dir, id); err == nil {
			t.Errorf("expected LoadCustomManifest to reject %q", id)
		}
		if err := apps.SaveCustomManifest(dir, &apps.AppManifest{ID: id}); err == nil {
			t.Errorf("expected SaveCustomManifest to reject %q", id)
		}
	}
	if _, err := storage.ListCategoryFiles(dir, "../../outside"); err == nil {
		t.Fatal("expected ListCategoryFiles to reject path traversal category")
	}
}

func TestUSBVerifyManifestRejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(dir, outside)
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"version":"1","files":[{"rel_path":%q,"size":6,"sha256":"00"}]}`, filepath.ToSlash(rel))
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := usb.VerifyManifest(dir); err == nil || !strings.Contains(err.Error(), "escapes target directory") {
		t.Fatalf("expected VerifyManifest to reject escaping path, got: %v", err)
	}
}

func TestSecurityMiddlewareAndHandlersConcurrency(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP);
		CREATE TABLE app_states (id TEXT PRIMARY KEY, name TEXT, category TEXT, image TEXT, container_id TEXT DEFAULT '', status TEXT DEFAULT 'stopped', port INTEGER DEFAULT 0, proxy_mode TEXT DEFAULT 'path', auto_start INTEGER DEFAULT 0, created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP);
		CREATE TABLE jobs (id TEXT PRIMARY KEY, type TEXT, target TEXT, status TEXT DEFAULT 'pending', progress REAL DEFAULT 0, progress_msg TEXT DEFAULT '', error_msg TEXT DEFAULT '', metadata TEXT DEFAULT '{}', created_at DATETIME DEFAULT CURRENT_TIMESTAMP, updated_at DATETIME DEFAULT CURRENT_TIMESTAMP, completed_at DATETIME);`); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if err := srv.RegisterRoutes(mux); err != nil {
		t.Fatal(err)
	}
	handler := srv.WrapWithSecurity(mux)

	// 1. Update check rejects invalid repo slug
	req := httptest.NewRequest(http.MethodGet, "/api/update/check?repo=../../evil", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid repo, got %d (%s)", rr.Code, rr.Body.String())
	}

	// 2. Host-only restart rejects remote LAN clients
	req = httptest.NewRequest(http.MethodPost, "/settings/restart", nil)
	req.RemoteAddr = "192.168.1.50:5555"
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for remote /settings/restart, got %d", rr.Code)
	}

	// 3. Cross-site POST rejected by CSRF guard
	req = httptest.NewRequest(http.MethodPost, "/api/lan/clients/permissions", strings.NewReader("ip=192.168.1.50"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	req.RemoteAddr = "127.0.0.1:12345"
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", rr.Code)
	}

	// 4. Client permissions rejects non-IP strings
	form := url.Values{"ip": {"not-an-ip"}, "block": {"ask"}}
	req = httptest.NewRequest(http.MethodPost, "/api/lan/clients/permissions", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "127.0.0.1:12345"
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusSeeOther || !strings.Contains(rr.Header().Get("Location"), "err=") {
		t.Fatalf("expected redirect with err for invalid IP, got %d loc=%q", rr.Code, rr.Header().Get("Location"))
	}

	// 5. LoadAnyManifest rejects path traversal ID
	if _, err := srv.loadAnyManifest("../../etc/passwd"); err == nil {
		t.Fatal("expected loadAnyManifest to reject traversal ID")
	}

	// 6. Site editor rejects traversal paths
	siteDir, err := srv.siteDirForID("site-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := safeSiteFilePath(siteDir, "../secret.txt"); err == nil {
		t.Fatal("expected safeSiteFilePath to reject ../secret.txt")
	}

	// 7. Concurrent rate-limiter and healthz stress check
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			r.RemoteAddr = fmt.Sprintf("192.168.1.%d:4000", (idx%20)+10)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Errorf("concurrent healthz got %d", w.Code)
			}
		}(i)
	}
	wg.Wait()
}
