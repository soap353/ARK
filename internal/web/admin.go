// admin.go handles all host & admin management actions: saving Settings, checking
// System stats, starting/stopping Docker/Podman containers, exporting to USB,
// applying updates, and restarting or shutting down Ark.
//
// Permission note: routes wrapped in localOnly allow the physical host AND any LAN
// device explicitly promoted to Admin in /system; routes wrapped in hostOnly (like
// Shutdown, Restart, Updates, and Admin promotion) are strictly physical-host-only.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ark/catalog"
	"ark/internal/apps"
	"ark/internal/docker"
	"ark/internal/jobs"
	"ark/internal/kiwix"
	"ark/internal/storage"
	"ark/internal/system"
	"ark/internal/tlsutil"
	"ark/internal/update"
	"ark/internal/usb"
)

var (
	onlineTimeProbeURL   = "https://www.google.com/generate_204"
	sharedTimeProbeClient = &http.Client{Timeout: 1500 * time.Millisecond}
)

// USBDriveView formats a mounted drive for the Settings USB wizard.
type USBDriveView struct {
	MountPoint   string
	FSType       string
	FreeGB       string
	TotalGB      string
	FAT32Warning bool
}

// USBCategoryView formats an ArkData category for USB export selection.
type USBCategoryView struct {
	Key       string
	Label     string
	FileCount int
	SizeText  string
	SizeBytes int64
}

// ---------------------------------------------------------------------------
// Settings Persistence & Form Handlers
// ---------------------------------------------------------------------------

func (s *Server) fetchSettings() map[string]string {
	out := map[string]string{
		"device_name":                "Ark",
		"port":                       "8080",
		"ui_theme":                   "almanac",
		"lan_enabled":                "true",
		"lan_drop_enabled":           "true",
		"opds_enabled":               "true",
		"allow_standalone_downloads": "true",
		"offline_mode_force":         "false",
		"battery_autostop_enabled":   "false",
		"battery_autostop_pct":       "15",
		"max_concurrent_jobs":        "3",
		"video_quality":              "balanced",
	}
	if s.db == nil {
		return out
	}
	rows, err := s.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err == nil {
			out[k] = v
		}
	}
	return out
}

func isSettingMapEnabled(cfg map[string]string, key string, defaultVal bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg[key]))
	if raw == "" {
		return defaultVal
	}
	return raw != "false" && raw != "0" && raw != "off" && raw != "no"
}

func (s *Server) isSettingEnabled(key string, defaultVal bool) bool {
	return isSettingMapEnabled(s.fetchSettings(), key, defaultVal)
}

func (s *Server) saveSettings(pairs map[string]string) error {
	if s.db == nil {
		return nil
	}
	for k, v := range pairs {
		if _, err := s.db.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`, k, v); err != nil {
			return err
		}
	}
	return nil
}

func parseCheckboxField(r *http.Request, name string) string {
	v := strings.ToLower(strings.TrimSpace(r.FormValue(name)))
	if v == "on" || v == "true" || v == "1" {
		return "true"
	}
	return "false"
}

func (s *Server) handleSettingsGeneral(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	prev := s.fetchSettings()
	newPort := strings.TrimSpace(r.FormValue("port"))
	if newPort != "" {
		if pNum, err := strconv.Atoi(newPort); err != nil || pNum < 1 || pNum > 65535 {
			redirectWithQuery(w, r, "/settings", "err", "Port must be a number between 1 and 65535.")
			return
		}
	}
	restartNeeded := newPort != "" && newPort != strings.TrimSpace(prev["port"])

	passcodeEnabled := parseCheckboxField(r, "lan_passcode_enabled")
	pin := strings.TrimSpace(r.FormValue("lan_passcode"))
	missingPasscode := false
	if passcodeEnabled == "true" && pin == "" && prev["lan_passcode_hash"] == "" {
		passcodeEnabled = "false"
		missingPasscode = true
	}

	battPct := strings.TrimSpace(r.FormValue("battery_autostop_pct"))
	if p, err := strconv.Atoi(battPct); err != nil || p < 5 || p > 95 {
		battPct = "15"
	}
	pairs := map[string]string{
		"device_name":                strings.TrimSpace(r.FormValue("device_name")),
		"port":                       newPort,
		"lan_enabled":                parseCheckboxField(r, "lan_enabled"),
		"lan_passcode_enabled":       passcodeEnabled,
		"lan_drop_enabled":           parseCheckboxField(r, "lan_drop_enabled"),
		"opds_enabled":               parseCheckboxField(r, "opds_enabled"),
		"allow_standalone_downloads": parseCheckboxField(r, "allow_standalone_downloads"),
		"offline_mode_force":         parseCheckboxField(r, "offline_mode_force"),
		"battery_autostop_enabled":   parseCheckboxField(r, "battery_autostop_enabled"),
		"battery_autostop_pct":       battPct,
		"peer_discoverable":          parseCheckboxField(r, "peer_discoverable"),
		"peer_allow_downloads":       parseCheckboxField(r, "peer_allow_downloads"),
		"peer_manual_hosts":          strings.TrimSpace(r.FormValue("peer_manual_hosts")),
	}
	if theme := strings.TrimSpace(r.FormValue("ui_theme")); theme != "" {
		pairs["ui_theme"] = validUITheme(theme)
	}
	_ = s.saveSettings(pairs)
	if pin != "" {
		_ = s.setLANPasscode(pin)
	}
	if missingPasscode {
		redirectWithQuery(w, r, "/settings", "err", "Enter a LAN passcode before enabling LAN passcode protection.")
		return
	}
	if restartNeeded {
		http.Redirect(w, r, "/settings?saved=1&restart_required=1", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) handleSettingsHTTPS(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	enabled := parseCheckboxField(r, "https_enabled") == "true"
	rawSub := strings.TrimSpace(r.FormValue("duckdns_subdomain"))
	sub, err := tlsutil.NormalizeDuckSubdomain(rawSub)
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	pairs := map[string]string{
		"https_enabled":     parseCheckboxField(r, "https_enabled"),
		"duckdns_subdomain": sub,
	}
	newToken := strings.TrimSpace(r.FormValue("duckdns_token"))
	if newToken != "" {
		pairs["duckdns_token"] = newToken
	}
	_ = s.saveSettings(pairs)
	if s.tlsMgr == nil {
		s.tlsMgr = tlsutil.NewManager(s.dataDir)
	}
	if err := s.tlsMgr.Configure(enabled, sub); err != nil {
		redirectWithQuery(w, r, "/settings", "err", "HTTPS configuration error: "+err.Error())
		return
	}
	msg := "HTTPS settings saved (active immediately — no restart needed)."
	if !enabled {
		msg = "HTTPS disabled. Serving plain HTTP immediately."
	}
	redirectWithQuery(w, r, "/settings", "msg", msg)
}

func (s *Server) handleAPIHTTPSStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, s.tlsMgr.Status())
}

func (s *Server) handleAPIHTTPSIssue(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	cfg := s.fetchSettings()
	if s.IsOfflineMode(cfg) {
		writeJSONError(w, http.StatusConflict, "Ark is currently offline. Connect to the internet to request or renew a Let's Encrypt certificate.")
		return
	}
	sub := strings.TrimSpace(r.FormValue("duckdns_subdomain"))
	if sub == "" {
		sub = cfg["duckdns_subdomain"]
	}
	sub, err := tlsutil.NormalizeDuckSubdomain(sub)
	if err != nil || sub == "" {
		writeJSONError(w, http.StatusBadRequest, "Enter a valid DuckDNS subdomain first (e.g. myark).")
		return
	}
	tok := strings.TrimSpace(r.FormValue("duckdns_token"))
	if tok == "" {
		tok = cfg["duckdns_token"]
	}
	if tok == "" {
		writeJSONError(w, http.StatusBadRequest, "Enter your DuckDNS token first.")
		return
	}
	_ = s.saveSettings(map[string]string{
		"https_enabled":     "true",
		"duckdns_subdomain": sub,
		"duckdns_token":     tok,
	})
	if s.tlsMgr == nil {
		s.tlsMgr = tlsutil.NewManager(s.dataDir)
	}
	if err := s.tlsMgr.Configure(true, sub); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if err := s.tlsMgr.ObtainDuckDNSCert(ctx, sub, tok); err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": s.tlsMgr.Status(),
	})
}

func (s *Server) handleSettingsAI(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	ctxVal := strings.TrimSpace(r.FormValue("ai_context_length"))
	var ctxNum int
	if ctxVal == "custom" {
		_, _ = fmt.Sscanf(strings.TrimSpace(r.FormValue("ai_context_length_custom")), "%d", &ctxNum)
	} else if ctxVal != "" {
		_, _ = fmt.Sscanf(ctxVal, "%d", &ctxNum)
	}
	if ctxNum < 0 {
		ctxNum = 0
	}
	pairs := map[string]string{
		"ai_server_url":     strings.TrimSpace(r.FormValue("ai_server_url")),
		"ai_chat_model":     strings.TrimSpace(r.FormValue("ai_chat_model")),
		"ai_embed_model":    strings.TrimSpace(r.FormValue("ai_embed_model")),
		"ai_context_length": fmt.Sprintf("%d", ctxNum),
	}
	if key := strings.TrimSpace(r.FormValue("ai_api_key")); key != "" {
		pairs["ai_api_key"] = key
	}
	_ = s.saveSettings(pairs)
	if strings.TrimSpace(r.FormValue("redirect")) == "/ask" {
		http.Redirect(w, r, "/ask?msg=Host+AI+defaults+saved#ai-settings", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/settings?saved=1#ai", http.StatusSeeOther)
}

func (s *Server) handleSettingsDownloads(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	_ = s.saveSettings(map[string]string{
		"max_concurrent_jobs": strings.TrimSpace(r.FormValue("max_concurrent_jobs")),
		"video_quality":       strings.TrimSpace(r.FormValue("video_quality")),
	})
	http.Redirect(w, r, "/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) populatePhase3Settings(ctx context.Context, data *PageData) {
	if drives, err := usb.ListDrives(ctx); err == nil {
		for _, d := range drives {
			data.USBDrives = append(data.USBDrives, USBDriveView{
				MountPoint:   d.MountPoint,
				FSType:       d.FSType,
				FreeGB:       storage.FormatBytesUint(d.FreeBytes),
				TotalGB:      storage.FormatBytesUint(d.TotalBytes),
				FAT32Warning: d.FAT32Warning,
			})
		}
	}

	if cats, err := usb.ScanCategories(ctx, s.dataDir); err == nil {
		for _, c := range cats {
			data.USBCategories = append(data.USBCategories, USBCategoryView{
				Key:       c.Key,
				Label:     c.Label,
				FileCount: c.FileCount,
				SizeText:  formatHumanBytes(c.SizeBytes),
				SizeBytes: c.SizeBytes,
			})
		}
	}

	if s.db != nil {
		if profiles, err := usb.ListProfiles(s.db); err == nil {
			data.USBProfiles = profiles
		}
	}

	data.RollbackAvailable = update.HasRollbackAvailable("")
	data.RollbackNotice = update.ConsumeRollbackNotice(s.dataDir)
}

func formatHumanBytes(b int64) string {
	return storage.FormatBytes(b)
}

func (s *Server) handleSettingsUSBProfile(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithQuery(w, r, "/settings", "err", "Invalid form submission")
		return
	}
	name := strings.TrimSpace(r.FormValue("profile_name"))
	desc := strings.TrimSpace(r.FormValue("profile_desc"))
	cfg := usb.ExportConfig{
		Categories:          r.Form["categories"],
		IncludeDockerImages: r.FormValue("include_docker") != "",
		IncludeConfig:       r.FormValue("include_config") != "",
	}
	if s.db != nil {
		if err := usb.SaveProfile(s.db, name, desc, cfg); err != nil {
			redirectWithQuery(w, r, "/settings", "err", err.Error())
			return
		}
	}
	redirectWithQuery(w, r, "/settings", "msg", "USB export profile saved.")
}

func (s *Server) handleSettingsUSBExport(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if err := r.ParseForm(); err != nil {
		redirectWithQuery(w, r, "/settings", "err", "Invalid form submission")
		return
	}

	target := strings.TrimSpace(r.FormValue("target_path"))
	if target == "custom" || target == "" {
		target = strings.TrimSpace(r.FormValue("custom_path"))
	}
	if target == "" {
		redirectWithQuery(w, r, "/settings", "err", "Select a target drive or enter a custom destination path.")
		return
	}

	categories := r.Form["categories"]
	includeDocker := r.FormValue("include_docker") != ""
	includeConfig := r.FormValue("include_config") != ""
	if len(categories) == 0 && !includeDocker && !includeConfig {
		redirectWithQuery(w, r, "/settings", "err", "Select at least one content category, Docker images, or settings to export.")
		return
	}

	exePath, _ := os.Executable()
	cfg := usb.ExportConfig{
		TargetPath:          target,
		Categories:          categories,
		IncludeDockerImages: includeDocker,
		IncludeConfig:       includeConfig,
		BinaryPath:          exePath,
	}
	if includeDocker {
		cfg.DockerImageNames = s.installedImageNames()
	}

	if s.queue != nil {
		metaBytes, _ := json.Marshal(cfg)
		job := &jobs.Job{
			ID:          fmt.Sprintf("job-usb-%d", time.Now().UnixNano()),
			Type:        jobs.TypeUSB,
			Target:      target,
			Status:      jobs.StatusPending,
			ProgressMsg: "Queued USB offline bundle export...",
			Metadata:    string(metaBytes),
		}
		if err := s.queue.Submit(r.Context(), job); err != nil {
			redirectWithQuery(w, r, "/settings", "err", "Failed to enqueue USB export: "+err.Error())
			return
		}
		http.Redirect(w, r, "/system", http.StatusSeeOther)
		return
	}

	if _, err := usb.ExportToUSB(r.Context(), s.dataDir, cfg, nil, nil); err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	redirectWithQuery(w, r, "/settings", "msg", "USB export completed.")
}

func (s *Server) installedImageNames() []string {
	var images []string
	seen := make(map[string]bool)
	if s.db == nil {
		return images
	}
	rows, err := s.db.Query(`SELECT image FROM app_states WHERE COALESCE(image, '') != ''`)
	if err != nil {
		return images
	}
	defer rows.Close()
	for rows.Next() {
		var img string
		if rows.Scan(&img) == nil && !seen[img] {
			seen[img] = true
			images = append(images, img)
		}
	}
	return images
}

// ---------------------------------------------------------------------------
// Signed Offline & GitHub Self-Update + Lifecycle Controls
// ---------------------------------------------------------------------------

func (s *Server) resolveGitHubRepo() string {
	settings := s.fetchSettings()
	if r := strings.TrimSpace(settings["github_repo"]); r != "" {
		return r
	}
	if envR := strings.TrimSpace(os.Getenv("ARK_GITHUB_REPO")); envR != "" {
		return envR
	}
	return update.DefaultGitHubRepo
}

func (s *Server) handleAPIUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		repo = s.resolveGitHubRepo()
	} else if !update.IsValidRepo(repo) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid GitHub repository (expected owner/repo)"})
		return
	}
	apiBase := strings.TrimSpace(os.Getenv("ARK_GITHUB_API_URL"))
	rel, err := update.CheckGitHubRelease(r.Context(), nil, apiBase, repo, update.ArkVersion)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "release": rel})
}

func (s *Server) handleSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	src := strings.TrimSpace(r.FormValue("update_source"))
	if src == "" {
		redirectWithQuery(w, r, "/settings", "err", "Enter the update bundle directory or mounted USB path.")
		return
	}

	pubKey, err := update.DefaultPublicKey()
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	m, newBin, err := update.LoadUpdateFromDir(src, pubKey)
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", "Update rejected: "+err.Error())
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	exePath = update.ResolveExecutablePath(exePath)
	s.stopAllContainersForLifecycle(r.Context())
	if err := update.ApplyUpdate(exePath, newBin, s.dataDir, update.ArkVersion, m.Version); err != nil {
		redirectWithQuery(w, r, "/settings", "err", "Apply update failed: "+err.Error())
		return
	}
	redirectWithQuery(w, r, "/settings", "msg", fmt.Sprintf("Update v%s verified and staged with DB snapshot. Restart Ark to complete upgrade.", m.Version))
}

func (s *Server) handleSettingsUpdateGitHub(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	repo := strings.TrimSpace(r.FormValue("github_repo"))
	if repo == "" {
		repo = s.resolveGitHubRepo()
	} else if !update.IsValidRepo(repo) {
		redirectWithQuery(w, r, "/settings", "err", "Invalid GitHub repository (expected owner/repo).")
		return
	} else {
		_ = s.saveSettings(map[string]string{"github_repo": repo})
	}

	apiBase := strings.TrimSpace(os.Getenv("ARK_GITHUB_API_URL"))
	rel, err := update.CheckGitHubRelease(r.Context(), nil, apiBase, repo, update.ArkVersion)
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", "GitHub release check failed: "+err.Error())
		return
	}
	if !rel.HasUpdate {
		redirectWithQuery(w, r, "/settings", "msg", fmt.Sprintf("Already up to date (v%s; latest GitHub release is %s).", update.ArkVersion, rel.TagName))
		return
	}

	exePath, err := os.Executable()
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	exePath = update.ResolveExecutablePath(exePath)

	s.stopAllContainersForLifecycle(r.Context())

	verifiedVia, err := update.DownloadAndApplyGitHubRelease(r.Context(), nil, rel, exePath, s.dataDir)
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", "GitHub self-update failed: "+err.Error())
		return
	}

	msg := fmt.Sprintf("Downloaded and staged Ark v%s from %s (%s) with DB snapshot. Restart Ark to launch the updated binary.", rel.Version, repo, verifiedVia)
	redirectWithQuery(w, r, "/settings", "msg", msg)
}

func (s *Server) handleSettingsRollback(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	exePath, err := os.Executable()
	if err != nil {
		redirectWithQuery(w, r, "/settings", "err", err.Error())
		return
	}
	exePath = update.ResolveExecutablePath(exePath)
	if err := update.Rollback(exePath, s.dataDir); err != nil {
		redirectWithQuery(w, r, "/settings", "err", "Rollback failed: "+err.Error())
		return
	}
	redirectWithQuery(w, r, "/settings", "msg", "Rolled back binary and database snapshot. Restart Ark to run the previous version.")
}

func (s *Server) stopAllContainersForLifecycle(ctx context.Context) {
	if s.docker != nil && s.docker.IsAvailable(ctx) {
		stopCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		_, _ = s.docker.StopAll(stopCtx, 2)
	}
	if s.db != nil {
		_, _ = s.db.Exec(`UPDATE app_states SET status = 'stopped', auto_start = 0, updated_at = CURRENT_TIMESTAMP WHERE status = 'running' OR auto_start = 1`)
		_, _ = s.db.Exec(`DELETE FROM jobs WHERE status = 'done'`)
		_ = system.RecordShutdownTime(ctx, s.db, time.Now())
	}
}

func (s *Server) triggerAsyncShutdown() {
	if s.onShutdown != nil {
		s.onShutdown()
	} else if p, err := os.FindProcess(os.Getpid()); err == nil {
		_ = p.Signal(syscall.SIGTERM)
	}
}

func stripPortArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-port" || a == "--port" {
			i++ // skip value arg
			continue
		}
		if strings.HasPrefix(a, "-port=") || strings.HasPrefix(a, "--port=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func stripEnvKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, prefix) {
			out = append(out, kv)
		}
	}
	return out
}

func (s *Server) handleSettingsRestart(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.stopAllContainersForLifecycle(r.Context())
	cfg := s.fetchSettings()
	targetScheme := "http:"
	targetPort := strings.TrimSpace(cfg["port"])
	if pNum, err := strconv.Atoi(targetPort); err != nil || pNum < 1 || pNum > 65535 {
		targetPort = "8080"
	}
	returnPath := sanitizeLocalRedirect(r.FormValue("redirect"))
	if returnPath == "/" {
		returnPath = "/settings"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, "<!DOCTYPE html><html><body style='font-family:system-ui;padding:2rem;background:#F5F2EB;color:#1C1F1D'><h2>Restarting Ark...</h2><p id='st'>Stopping services and relaunching the updated Ark binary. This page will reload automatically.</p><p id='alt' style='display:none'></p><script>(function(){var targetScheme=%q;var targetPort=%q;var returnPath=%q;var curPort=location.port||(location.protocol==='https:'?'443':'80');if(location.protocol!==targetScheme||curPort!==targetPort){var targetUrl=targetScheme+'//'+location.hostname+':'+targetPort+returnPath;var alt=document.getElementById('alt');alt.style.display='block';alt.textContent='Switching to ';var a=document.createElement('a');a.href=targetUrl;a.textContent=targetUrl;alt.appendChild(a);setTimeout(function(){location.href=targetUrl;},1800);return;}var sawDown=false;var tries=0;function poll(){tries++;fetch('/healthz',{cache:'no-store'}).then(function(r){if(r.ok&&(sawDown||tries>=4)){location.href=returnPath;}else{setTimeout(poll,650);}}).catch(function(){sawDown=true;setTimeout(poll,650);});}setTimeout(poll,1400);})();</script></body></html>", targetScheme, targetPort, returnPath)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Relaunch the executable on disk so binary updates and rollbacks take effect immediately.
	relaunched := false
	if os.Getenv("ARK_IN_CONTAINER") != "1" {
		if rawExe, err := os.Executable(); err == nil {
			exe := update.ResolveExecutablePath(rawExe)
			lowExe := strings.ToLower(exe)
			if exe != "" && !strings.HasSuffix(lowExe, ".test") && !strings.HasSuffix(lowExe, ".test.exe") {
				cmd := exec.Command(exe, stripPortArgs(os.Args[1:])...)
				cmd.Env = append(stripEnvKey(os.Environ(), "ARK_PORT"), "ARK_RESTART=1", "ARK_NO_BROWSER=1")
				prepareRestartCmd(cmd)
				if err := cmd.Start(); err != nil {
					log.Printf("[Ark] Restart relaunch failed (%s): %v", exe, err)
				} else {
					_ = cmd.Process.Release()
					relaunched = true
				}
			}
		}
	}
	if !relaunched && s.onRestart != nil {
		s.bgSeed.Store(newBGSeed())
		go func() {
			time.Sleep(250 * time.Millisecond)
			s.onRestart()
		}()
		return
	}
	go func() {
		time.Sleep(350 * time.Millisecond)
		s.triggerAsyncShutdown()
		time.Sleep(4500 * time.Millisecond)
		os.Exit(0)
	}()
}

func (s *Server) handleSettingsShutdown(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.stopAllContainersForLifecycle(r.Context())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<!DOCTYPE html><html><body style='font-family:system-ui;padding:2rem;background:#F5F2EB;color:#1C1F1D'><h2>Ark Service Stopped</h2><p>All Ark containers have been stopped cleanly and the background service has shut down. You may close this tab.</p></body></html>"))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	go func() {
		time.Sleep(250 * time.Millisecond)
		s.triggerAsyncShutdown()
		time.Sleep(3500 * time.Millisecond)
		os.Exit(0)
	}()
}

// ---------------------------------------------------------------------------
// System Telemetry Page, Runtime Setup, Time & Storage Space Checks
// ---------------------------------------------------------------------------

func (s *Server) listDownloadedFiles() []DownloadedFileView {
	if s.dataDir == "" {
		return nil
	}
	var out []DownloadedFileView
	seen := make(map[string]bool)
	addItem := func(name, mediaType, rel string) {
		rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		low := strings.ToLower(rel)
		if rel == "" || seen[low] || strings.Contains(low, "/.icons/") || filepath.Base(low) == "library.xml" {
			return
		}
		if strings.HasSuffix(low, ".part") || strings.HasSuffix(low, ".aria2") || strings.HasSuffix(low, ".miss") {
			return
		}
		seen[low] = true
		out = append(out, DownloadedFileView{Name: name, Type: mediaType, RelPath: rel})
	}

	for _, c := range []struct {
		cat   string
		label string
	}{
		{storage.CategoryZim, "ZIM"},
		{storage.CategoryMaps, "Maps"},
		{storage.CategoryVideo, "Video"},
		{storage.CategoryMusic, "Music"},
		{storage.CategoryBooks, "Books"},
		{storage.CategoryDocs, "Docs"},
	} {
		files, err := storage.ListCategoryFiles(s.dataDir, c.cat)
		if err != nil {
			continue
		}
		for _, f := range files {
			addItem(f.Name, c.label, f.Path)
		}
	}

	if fi, err := os.Stat(filepath.Join(s.dataDir, "druglabels", "druglabels.db")); err == nil && !fi.IsDir() {
		addItem("druglabels.db", "Drug Labels", "druglabels/druglabels.db")
	}

	sort.Slice(out, func(i, j int) bool {
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].RelPath < out[j].RelPath
	})
	return out
}

func (s *Server) handleSystem(w http.ResponseWriter, r *http.Request) {
	var wg sync.WaitGroup
	var sv *SystemView
	wg.Add(1)
	go func() {
		defer wg.Done()
		if m, err := system.CollectMetrics(r.Context(), s.dataDir); err == nil && m != nil {
			battStatus := "AC Power"
			battDetail := "No battery or UPS detected"
			if m.Battery.Present {
				if m.Battery.Charging {
					battStatus = "Charging"
				} else if m.Battery.OnBattery {
					battStatus = "On Battery"
				} else {
					battStatus = "Plugged In"
				}
				battDetail = battStatus
				if m.Battery.TimeLeftText != "" {
					battDetail += " · " + m.Battery.TimeLeftText + " left"
				}
			}
			sv = &SystemView{
				CPUPercent:     m.CPUPercent,
				RAMPercent:     m.RAMPercent,
				RAMUsedText:    storage.FormatBytesUint(m.RAMUsed),
				RAMTotalText:   storage.FormatBytesUint(m.RAMTotal),
				DiskPercent:    m.DiskPercent,
				DiskFreeText:   storage.FormatBytesUint(m.DiskFree),
				DiskTotalText:  storage.FormatBytesUint(m.DiskTotal),
				Hostname:       m.Hostname,
				OS:             m.OS,
				UptimeText:     fmt.Sprintf("%dh %dm", m.Uptime/3600, (m.Uptime%3600)/60),
				BatteryPresent: m.Battery.Present,
				BatteryPercent: m.Battery.Percent,
				BatteryStatus:  battStatus,
				BatteryDetail:  battDetail,
			}
		}
	}()

	var containers []ContainerView
	if s.docker != nil && s.docker.IsAvailable(r.Context()) {
		if list, err := s.docker.ListArkContainers(r.Context()); err == nil {
			containers = make([]ContainerView, len(list))
			statsCtx, statsCancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
			defer statsCancel()
			for i, c := range list {
				containers[i] = ContainerView{
					AppID:      c.AppID,
					Name:       c.Name,
					Image:      c.Image,
					Status:     c.Status,
					CPUText:    "-",
					MemoryText: "-",
				}
				if c.Status == "running" {
					wg.Add(1)
					go func(idx int, appID string) {
						defer wg.Done()
						if st, err := s.docker.Stats(statsCtx, appID); err == nil && st != nil {
							containers[idx].CPUText = fmt.Sprintf("%.1f%%", st.CPUPercent)
							containers[idx].MemoryText = storage.FormatBytesUint(st.MemoryBytes)
						}
					}(i, c.AppID)
				}
			}
		}
	}
	wg.Wait()

	jobsList := s.fetchRecentSessionJobs(5)
	freeText, totalText, usedText, pct, arkPct, otherPct, arkUsedText := s.getStorageBreakdown(r.Context())
	rtOnline, rtLabel, canInstallRt := s.runtimeStatus(r.Context())
	storRep, _ := storage.AnalyzeStorage(r.Context(), s.dataDir)

	data := PageData{
		Title:               "System",
		ActiveNav:           "system",
		FlashMsg:            strings.TrimSpace(r.URL.Query().Get("msg")),
		FlashErr:            strings.TrimSpace(r.URL.Query().Get("err")),
		SystemMetrics:       sv,
		Containers:          containers,
		DockerOnline:        rtOnline,
		RuntimeLabel:        rtLabel,
		CanInstallRuntime:   canInstallRt,
		LastDowntime:        system.GetDowntimeInfo(r.Context(), s.db),
		StorageFreeText:     freeText,
		StorageTotalText:    totalText,
		StorageUsedText:     usedText,
		StorageUsedPercent:  pct,
		StorageArkPercent:   arkPct,
		StorageOtherPercent: otherPct,
		ArkDataUsedText:     arkUsedText,
		Jobs:                jobsList,
		DownloadedFiles:     s.listDownloadedFiles(),
		LANClients:          s.listAllLANClients(),
		HasActiveJobs:       hasActive(jobsList),
		StorageReport:       storRep,
	}
	s.render(w, r, "system.html", data)
}

func (s *Server) handleAPIStorageAnalyze(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	rep, err := storage.AnalyzeStorage(r.Context(), s.dataDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleAPIContainerRestart(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	appID := strings.TrimSpace(r.FormValue("id"))
	if apps.IsValidAppID(appID) && s.docker != nil && s.docker.IsAvailable(r.Context()) {
		_ = s.docker.Restart(r.Context(), appID, 2)
	}
	http.Redirect(w, r, sanitizeLocalRedirect(r.FormValue("redirect")), http.StatusSeeOther)
}

func (s *Server) handleAPIContainerLogs(w http.ResponseWriter, r *http.Request) {
	appID := strings.TrimSpace(r.URL.Query().Get("id"))
	if !apps.IsValidAppID(appID) || s.docker == nil || !s.docker.IsAvailable(r.Context()) {
		http.Error(w, "Docker or app unavailable", http.StatusServiceUnavailable)
		return
	}
	rc, err := s.docker.Logs(r.Context(), appID, 200)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.Copy(w, io.LimitReader(rc, 256*1024))
}

func (s *Server) handleAPISystemTime(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	now := time.Now()
	source := "device"
	if onlineTimeProbeURL != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 1500*time.Millisecond)
		defer cancel()
		if req, err := http.NewRequestWithContext(ctx, http.MethodHead, onlineTimeProbeURL, nil); err == nil {
			if resp, err := sharedTimeProbeClient.Do(req); err == nil {
				_ = resp.Body.Close()
				if dateHdr := resp.Header.Get("Date"); dateHdr != "" {
					if parsed, err := http.ParseTime(dateHdr); err == nil {
						now = parsed.In(time.Local)
						source = "online"
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"unix_ms": now.UnixMilli(),
		"iso":     now.Format(time.RFC3339),
		"source":  source,
	})
}

func (s *Server) handleAPISystemInstallRuntime(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	msg, err := docker.InstallPodmanRuntime(r.Context(), s.dataDir)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if cli, cerr := docker.NewClient(); cerr == nil {
		_ = cli.EnsureDaemonRunning(r.Context())
		s.SetDockerClient(cli)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "runtime": cli.RuntimeName()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "runtime": "Podman"})
}

func (s *Server) handleAPISystemRuntime(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	online, label, canInstall := s.runtimeStatus(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"online":      online,
		"label":       label,
		"can_install": canInstall,
	})
}

func (s *Server) estimateDownloadBytes(ctx context.Context, rawType, target string, sizeHint int64) int64 {
	if sizeHint > 0 {
		return sizeHint
	}
	switch strings.ToLower(strings.TrimSpace(rawType)) {
	case "preset":
		var total int64
		for _, res := range kiwix.ResolvePresetResources(target) {
			if res.SizeMB > 0 {
				total += int64(res.SizeMB) * 1024 * 1024
			}
		}
		if total > 0 {
			return total
		}
		norm := strings.ToLower(strings.TrimSpace(target))
		for _, opt := range kiwix.GetWikipediaOptions() {
			if norm == strings.ToLower(opt.ID) || norm == strings.ToLower(opt.PresetTarget) {
				if parsed := storage.ParseSizeText(opt.SizeLabel); parsed > 0 {
					return parsed
				}
			}
		}
	case "map_extract":
		if opt := kiwix.FindCountryMapBySlug(target); opt != nil {
			return storage.ParseSizeText(opt.SizeEstimate)
		}
	}
	if s.db != nil && (strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://")) {
		var sz int64
		if err := s.db.QueryRow(`SELECT COALESCE(size_bytes, 0) FROM catalog_items WHERE url = ? LIMIT 1`, target).Scan(&sz); err == nil && sz > 0 {
			return sz
		}
	}
	return storage.ProbeRemoteSize(ctx, target)
}

func (s *Server) checkDownloadSpace(ctx context.Context, rawType, target string, sizeHint int64) (storage.SpaceCheckResult, bool) {
	est := s.estimateDownloadBytes(ctx, rawType, target, sizeHint)
	res, err := storage.CheckDiskSpaceForPath(ctx, s.dataDir, est)
	if err != nil {
		return storage.SpaceCheckResult{}, false
	}
	return res, true
}

func (s *Server) handleAPIStorageCheckSpace(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	rawType := strings.TrimSpace(r.URL.Query().Get("type"))
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	var sizeHint int64
	if sb := strings.TrimSpace(r.URL.Query().Get("size_bytes")); sb != "" {
		if parsed, err := strconv.ParseInt(sb, 10, 64); err == nil && parsed > 0 {
			sizeHint = parsed
		}
	}
	res, ok := s.checkDownloadSpace(r.Context(), rawType, target, sizeHint)
	if !ok {
		res = storage.EvaluateSpace(0, 0, sizeHint)
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------------------------------------------------------------------------
// Custom Docker Apps, Manifest Lookup & Port Configuration
// ---------------------------------------------------------------------------

func (s *Server) loadAnyManifest(appID string) (*apps.AppManifest, error) {
	if !apps.IsValidAppID(appID) {
		return nil, fmt.Errorf("invalid app id %q", appID)
	}
	var m *apps.AppManifest
	var err error
	catDir := findCatalogDir()
	if loaded, lerr := apps.LoadManifest(filepath.Join(catDir, appID, "app.yaml")); lerr == nil {
		m = loaded
	} else if loaded, lerr := apps.LoadManifestFS(catalog.FS, appID+"/app.yaml"); lerr == nil {
		m = loaded
	} else {
		m, err = apps.LoadCustomManifest(s.dataDir, appID)
		if err != nil {
			return nil, err
		}
	}
	if s.db != nil {
		var savedPort int
		var savedProxy string
		if qerr := s.db.QueryRow(`SELECT COALESCE(port, 0), COALESCE(proxy_mode, '') FROM app_states WHERE id = ?`, appID).Scan(&savedPort, &savedProxy); qerr == nil {
			if savedProxy == "port" || savedProxy == "path" {
				m.Proxy = savedProxy
			}
			if savedPort > 0 && m.Proxy == "port" {
				m.HostPort = savedPort
			}
		}
	}
	return m, nil
}

func (s *Server) handleAPICustomAppSave(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	redirectBase := "/"
	name := strings.TrimSpace(r.FormValue("name"))
	image := strings.TrimSpace(r.FormValue("image"))
	portStr := strings.TrimSpace(r.FormValue("port"))
	proxyMode := strings.TrimSpace(r.FormValue("proxy_mode"))
	envRaw := r.FormValue("env")
	volSubdir := strings.TrimSpace(r.FormValue("volume_target"))

	if name == "" || image == "" {
		redirectWithQuery(w, r, redirectBase, "err", "App name and Docker image are required.")
		return
	}
	id := apps.SanitizeCustomAppID(name)
	if id == "" {
		redirectWithQuery(w, r, redirectBase, "err", "Name must contain at least 2 alphanumeric characters.")
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		redirectWithQuery(w, r, redirectBase, "err", "Valid container port (1-65535) required.")
		return
	}
	if proxyMode != "port" {
		proxyMode = "path"
	}

	envMap := make(map[string]string)
	for _, line := range strings.Split(envRaw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			envMap[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}

	var vols []string
	if volSubdir != "" && strings.HasPrefix(volSubdir, "/") {
		vols = append(vols, fmt.Sprintf("custom/%s:%s:rw", id, volSubdir))
	}

	m := &apps.AppManifest{
		Version:  1,
		ID:       id,
		Name:     name,
		Category: "custom",
		Image:    image,
		Port:     port,
		Proxy:    proxyMode,
		Env:      envMap,
		Volumes:  vols,
	}

	if err := apps.SaveCustomManifest(s.dataDir, m); err != nil {
		redirectWithQuery(w, r, redirectBase, "err", "Save custom app failed: "+err.Error())
		return
	}
	if s.db != nil {
		_, _ = s.db.Exec(`
			INSERT INTO app_states (id, name, category, image, status, proxy_mode, auto_start, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'stopped', ?, 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			ON CONFLICT(id) DO UPDATE SET name = excluded.name, image = excluded.image, proxy_mode = excluded.proxy_mode, updated_at = CURRENT_TIMESTAMP
		`, m.ID, m.Name, m.Category, m.Image, m.Proxy)
	}
	redirectWithQuery(w, r, redirectBase, "msg", "Added custom container '"+m.Name+"'. Right-click the tile to start it.")
}

func (s *Server) handleAPIAppUpdateImage(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	appID := strings.TrimSpace(r.FormValue("id"))
	m, err := s.loadAnyManifest(appID)
	if err != nil {
		redirectWithQuery(w, r, "/", "err", "App not found: "+appID)
		return
	}
	if strings.HasPrefix(m.Image, "native/") {
		redirectWithQuery(w, r, "/", "msg", m.Name+" is a built-in native feature and updates with Ark.")
		return
	}
	if s.docker == nil || !s.docker.IsAvailable(r.Context()) {
		redirectWithQuery(w, r, "/", "err", "Docker/Podman engine unavailable")
		return
	}
	ctx := r.Context()
	wasRunning := false
	if existing, ferr := s.docker.FindContainerByAppID(ctx, appID); ferr == nil && existing != nil && strings.EqualFold(existing.State, "running") {
		wasRunning = true
	}
	if !strings.HasPrefix(m.Image, "ark/") {
		if err := s.docker.Pull(ctx, m.Image); err != nil {
			redirectWithQuery(w, r, "/", "err", "Pull failed for "+m.Image+": "+err.Error())
			return
		}
	}
	_ = s.docker.Remove(ctx, appID, true)
	if wasRunning {
		if err := s.startAppContainer(ctx, appID); err != nil {
			redirectWithQuery(w, r, "/", "err", "Restart after pull failed: "+err.Error())
			return
		}
	} else if s.db != nil {
		_, _ = s.db.Exec(`UPDATE app_states SET status = 'stopped', auto_start = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, appID)
	}
	redirectWithQuery(w, r, "/", "msg", "Updated "+m.Name+" to latest "+m.Image)
}

func (s *Server) arkListenPort() int {
	if s.db != nil {
		var raw string
		if err := s.db.QueryRow(`SELECT value FROM settings WHERE key = 'port'`).Scan(&raw); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(raw)); perr == nil && p > 0 && p <= 65535 {
				return p
			}
		}
	}
	return 8080
}

func (s *Server) handleAPIAppChangePort(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var appID string
	var newPort int
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			ID   string `json:"id"`
			Port int    `json:"port"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		appID = strings.TrimSpace(body.ID)
		newPort = body.Port
	} else {
		appID = strings.TrimSpace(r.FormValue("id"))
		pStr := strings.TrimSpace(r.FormValue("port"))
		if pStr != "" {
			p, err := strconv.Atoi(pStr)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "Port must be a number (0 for auto, or 1024-65535).")
				return
			}
			newPort = p
		}
	}
	if appID == "" {
		writeJSONError(w, http.StatusBadRequest, "app id is required")
		return
	}
	m, err := s.loadAnyManifest(appID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "App not found: "+appID)
		return
	}
	if strings.HasPrefix(m.Image, "native/") {
		writeJSONError(w, http.StatusBadRequest, "Built-in native features share Ark's port and cannot be reassigned.")
		return
	}
	if newPort != 0 && (newPort < 1024 || newPort > 65535) {
		writeJSONError(w, http.StatusBadRequest, "Port must be 0 (Auto / Path Proxy) or between 1024 and 65535.")
		return
	}
	if newPort > 0 && newPort == s.arkListenPort() {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("Port %d is used by Ark itself. Choose another port.", newPort))
		return
	}
	if newPort > 0 && s.db != nil {
		var conflictID, conflictName string
		if qerr := s.db.QueryRow(`SELECT id, COALESCE(name, id) FROM app_states WHERE port = ? AND id != ? AND proxy_mode = 'port' LIMIT 1`, newPort, appID).Scan(&conflictID, &conflictName); qerr == nil && conflictID != "" {
			writeJSONError(w, http.StatusConflict, fmt.Sprintf("Port %d is already assigned to %s.", newPort, conflictName))
			return
		}
	}

	newProxy := "path"
	if newPort > 0 {
		newProxy = "port"
	}

	// Persist to custom manifest if one exists (hosted websites & custom Docker images).
	if cm, cerr := apps.LoadCustomManifest(s.dataDir, appID); cerr == nil && cm != nil {
		cm.HostPort = newPort
		cm.Proxy = newProxy
		if serr := apps.SaveCustomManifest(s.dataDir, cm); serr != nil {
			writeJSONError(w, http.StatusInternalServerError, "Failed to save manifest: "+serr.Error())
			return
		}
	}

	wasRunning := false
	if s.db != nil {
		var st string
		if qerr := s.db.QueryRow(`SELECT COALESCE(status, 'stopped') FROM app_states WHERE id = ?`, appID).Scan(&st); qerr == nil {
			wasRunning = strings.EqualFold(st, "running")
		}
		_, _ = s.db.Exec(`UPDATE app_states SET port = ?, proxy_mode = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, newPort, newProxy, appID)
	}

	ctx := r.Context()
	if s.docker != nil && s.docker.IsAvailable(ctx) {
		if existing, ferr := s.docker.FindContainerByAppID(ctx, appID); ferr == nil && existing != nil {
			if strings.EqualFold(existing.State, "running") {
				wasRunning = true
			}
			// Remove existing container so EnsureRunning recreates it with the new port binding.
			_ = s.docker.Remove(ctx, appID, true)
		}
		if s.proxy != nil {
			s.proxy.Unregister(appID)
		}
		if wasRunning {
			startCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if serr := s.startAppContainer(startCtx, appID); serr != nil {
				if s.db != nil {
					_, _ = s.db.Exec(`UPDATE app_states SET status = 'stopped', updated_at = CURRENT_TIMESTAMP WHERE id = ?`, appID)
				}
				writeJSONError(w, http.StatusInternalServerError, "Port saved, but container restart failed: "+serr.Error())
				return
			}
		}
	}

	m.HostPort = newPort
	m.Proxy = newProxy
	effectiveStatus := "stopped"
	if wasRunning {
		effectiveStatus = "running"
	}
	openURL := resolveAppOpenURL(m, newPort, effectiveStatus)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"id":         appID,
		"port":       newPort,
		"proxy_mode": newProxy,
		"status":     effectiveStatus,
		"open_url":   openURL,
	})
}
