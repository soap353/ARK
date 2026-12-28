// Package update handles Ed25519/SHA-256 offline update bundle verification,
// atomic binary + SQLite snapshot swaps, automatic startup rollback on failed
// updates, and GitHub commit-based self-updates built from source tarballs.
package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// DefaultGitHubRepo is the upstream GitHub repository checked for self-updates.
const DefaultGitHubRepo = "soap353/ARK"

var (
	sharedGitHubClient         = &http.Client{Timeout: 15 * time.Second}
	sharedReleaseDownloadClient = &http.Client{Timeout: 5 * time.Minute}
)

// ArkVersion is the current Command Center build label (overridable via -ldflags -X).
var ArkVersion = "0.3.0"

// ArkCommit is the Git commit SHA of this build (overridable via -ldflags -X).
var ArkCommit = ""

// ShortCommit returns up to the first 7 characters of a commit SHA.
func ShortCommit(sha string) string {
	s := strings.TrimSpace(sha)
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// CurrentCommit returns ArkCommit, or the VCS revision embedded by Go, or "".
func CurrentCommit() string {
	if s := strings.TrimSpace(ArkCommit); s != "" {
		return s
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, kv := range bi.Settings {
			if kv.Key == "vcs.revision" && strings.TrimSpace(kv.Value) != "" {
				return strings.TrimSpace(kv.Value)
			}
		}
	}
	return ""
}

// EmbeddedPublicKeyHex is the Ed25519 release signing public key (32-byte hex).
// Override at build time with -ldflags "-X ark/internal/update.EmbeddedPublicKeyHex=<hex>"
// or at runtime via the ARK_UPDATE_PUBKEY_HEX environment variable.
var EmbeddedPublicKeyHex = ""

// Manifest describes a signed Ark binary update bundle (e.g., on USB or downloaded release).
type Manifest struct {
	Version      string `json:"version"`
	Filename     string `json:"filename"`
	SHA256       string `json:"sha256"`
	SignatureHex string `json:"signature_hex"`
	Changelog    string `json:"changelog,omitempty"`
}

// PendingMarker records an in-progress binary swap until the new process confirms healthy startup.
type PendingMarker struct {
	FromVersion string    `json:"from_version"`
	ToVersion   string    `json:"to_version"`
	DBBackup    string    `json:"db_backup"`
	CreatedAt   time.Time `json:"created_at"`
}

// ResolveExecutablePath normalizes os.Executable() after an in-place update or rollback.
// On Linux, replacing a running binary can append " (deleted)" to /proc/self/exe;
// after ApplyUpdate/Rollback renames the running binary to *.old, os.Executable()
// points to the .old file. This returns the active path on disk when it exists.
func ResolveExecutablePath(rawExe string) string {
	exe := strings.TrimSpace(rawExe)
	if exe == "" {
		return ""
	}
	if trimmed, ok := strings.CutSuffix(exe, " (deleted)"); ok {
		if _, err := os.Stat(trimmed); err == nil {
			exe = trimmed
		}
	}
	if trimmed, ok := strings.CutSuffix(exe, ".old"); ok {
		if _, err := os.Stat(trimmed); err == nil {
			exe = trimmed
		}
	}
	return exe
}

// IsValidRepo reports whether repo is a safe GitHub "owner/name" slug.
func IsValidRepo(repo string) bool {
	repo = strings.TrimSpace(repo)
	if repo == "" || strings.Contains(repo, "..") || strings.ContainsAny(repo, "?#\\ \t\r\n") {
		return false
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return false
	}
	isSafe := func(s string) bool {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
		return true
	}
	return isSafe(owner) && isSafe(name)
}

// HasSigningKey reports whether a valid Ed25519 public key is configured via build ldflags or ARK_UPDATE_PUBKEY_HEX.
func HasSigningKey() bool {
	_, err := DefaultPublicKey()
	return err == nil
}

// DefaultPublicKey decodes ARK_UPDATE_PUBKEY_HEX (if set) or EmbeddedPublicKeyHex.
func DefaultPublicKey() (ed25519.PublicKey, error) {
	hexKey := strings.TrimSpace(os.Getenv("ARK_UPDATE_PUBKEY_HEX"))
	if hexKey == "" {
		hexKey = strings.TrimSpace(EmbeddedPublicKeyHex)
	}
	if hexKey == "" {
		return nil, fmt.Errorf("offline update signing key is not configured (set ARK_UPDATE_PUBKEY_HEX or build with EmbeddedPublicKeyHex)")
	}
	raw, err := hex.DecodeString(hexKey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid ed25519 update public key")
	}
	return ed25519.PublicKey(raw), nil
}

// SigningPayload produces the canonical byte string covered by an update manifest signature.
func SigningPayload(m Manifest) []byte {
	return []byte(fmt.Sprintf("ark-update:v1:%s:%s:%s", strings.TrimSpace(m.Version), strings.TrimSpace(m.Filename), strings.ToLower(strings.TrimSpace(m.SHA256))))
}

// VerifyFileSHA256 computes the SHA-256 hex digest of path and compares it with expectedHex.
func VerifyFileSHA256(path, expectedHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actual := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(actual, strings.TrimSpace(expectedHex)) {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", filepath.Base(path), actual, expectedHex)
	}
	return nil
}

// VerifyManifestAndBinary validates the Ed25519 signature and binary SHA-256 checksum inside dir.
func VerifyManifestAndBinary(dir string, m Manifest, pubKey ed25519.PublicKey) (string, error) {
	if len(pubKey) != ed25519.PublicKeySize {
		return "", errors.New("invalid ed25519 public key length")
	}
	sig, err := hex.DecodeString(strings.TrimSpace(m.SignatureHex))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return "", errors.New("invalid update signature encoding")
	}
	if !ed25519.Verify(pubKey, SigningPayload(m), sig) {
		return "", errors.New("update signature verification failed: tampered or untrusted release")
	}

	cleanName := filepath.Base(strings.TrimSpace(m.Filename))
	if cleanName == "" || cleanName == "." || cleanName == ".." {
		return "", errors.New("invalid binary filename in update manifest")
	}
	binPath := filepath.Join(dir, cleanName)
	if err := VerifyFileSHA256(binPath, m.SHA256); err != nil {
		return "", err
	}
	return binPath, nil
}

// LoadUpdateFromDir reads update-manifest.json in dir and verifies its signature and binary checksum.
func LoadUpdateFromDir(dir string, pubKey ed25519.PublicKey) (Manifest, string, error) {
	var m Manifest
	raw, err := os.ReadFile(filepath.Join(dir, "update-manifest.json"))
	if err != nil {
		return m, "", fmt.Errorf("read update-manifest.json: %w", err)
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, "", fmt.Errorf("parse update-manifest.json: %w", err)
	}
	binPath, err := VerifyManifestAndBinary(dir, m, pubKey)
	if err != nil {
		return m, "", err
	}
	return m, binPath, nil
}

// VacuumSQLite creates a WAL-safe SQLite snapshot at dstDB using VACUUM INTO, falling back to file copy.
func VacuumSQLite(srcDB, dstDB string) error {
	_ = os.Remove(dstDB)
	if _, err := os.Stat(srcDB); err != nil {
		return err
	}
	if d, err := sql.Open("sqlite", srcDB); err == nil {
		escaped := strings.ReplaceAll(dstDB, "'", "''")
		_, vErr := d.Exec(fmt.Sprintf("VACUUM INTO '%s'", escaped))
		_ = d.Close()
		if vErr == nil {
			return nil
		}
	}
	_, err := copyFile(srcDB, dstDB, 0600)
	return err
}

// SnapshotDB creates a consistent SQLite snapshot of dbPath under <dataDir>/backups/ark.db.<tag>.
func SnapshotDB(dbPath, dataDir, tag string) (string, error) {
	backupDir := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		return "", err
	}
	safeTag := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(strings.TrimSpace(tag))
	if safeTag == "" {
		safeTag = time.Now().Format("20060102-150405")
	}
	dst := filepath.Join(backupDir, "ark.db."+safeTag)
	if err := VacuumSQLite(dbPath, dst); err != nil {
		return "", err
	}
	return dst, nil
}

// ApplyUpdate snapshots ark.db, backs up binPath to binPath.old, installs newBinPath, and writes update.pending.
func ApplyUpdate(binPath, newBinPath, dataDir, fromVersion, toVersion string) error {
	if _, err := os.Stat(newBinPath); err != nil {
		return fmt.Errorf("new binary missing: %w", err)
	}
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return err
	}

	dbPath := filepath.Join(dataDir, "ark.db")
	var dbBackup string
	if _, err := os.Stat(dbPath); err == nil {
		snapPath, err := SnapshotDB(dbPath, dataDir, fromVersion)
		if err != nil {
			return fmt.Errorf("snapshot database before update: %w", err)
		}
		dbBackup = snapPath
	}

	oldPath := binPath + ".old"
	_ = os.Remove(oldPath)
	if _, err := os.Stat(binPath); err == nil {
		// Rename works on both Linux and Windows even when binPath is currently executing.
		if err := os.Rename(binPath, oldPath); err != nil {
			return fmt.Errorf("backup existing binary: %w", err)
		}
	}

	if _, err := copyFile(newBinPath, binPath, 0755); err != nil {
		// Attempt immediate restore if placing the new binary fails.
		_ = os.Rename(oldPath, binPath)
		return fmt.Errorf("install new binary: %w", err)
	}

	marker := PendingMarker{
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		DBBackup:    dbBackup,
		CreatedAt:   time.Now().UTC(),
	}
	raw, _ := json.MarshalIndent(marker, "", "  ")
	return os.WriteFile(filepath.Join(dataDir, "update.pending"), raw, 0644)
}

// ConfirmHealthy clears the pending update and boot-attempt markers once startup succeeds.
func ConfirmHealthy(dataDir string) error {
	_ = os.Remove(filepath.Join(dataDir, "update.booting"))
	err := os.Remove(filepath.Join(dataDir, "update.pending"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// MarkBootingOrRecover protects startup after an update: on the first boot with update.pending
// it writes update.booting; if update.booting already exists (previous boot crashed), it rolls back.
func MarkBootingOrRecover(binPath, dataDir string) (bool, error) {
	pendingPath := filepath.Join(dataDir, "update.pending")
	if _, err := os.Stat(pendingPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	bootingPath := filepath.Join(dataDir, "update.booting")
	if _, err := os.Stat(bootingPath); err == nil {
		_ = os.Remove(bootingPath)
		if err := Rollback(binPath, dataDir); err != nil {
			return false, err
		}
		return true, nil
	}
	_ = os.WriteFile(bootingPath, []byte(time.Now().UTC().Format(time.RFC3339)), 0644)
	return false, nil
}

// Rollback restores binPath.old -> binPath and restores the saved DB snapshot when present.
func Rollback(binPath, dataDir string) error {
	oldPath := binPath + ".old"
	if _, err := os.Stat(oldPath); err != nil {
		return fmt.Errorf("no previous binary backup found at %s", oldPath)
	}

	// Read pending marker first to locate the exact pre-update DB snapshot if present.
	var dbSnap string
	pendingPath := filepath.Join(dataDir, "update.pending")
	if raw, err := os.ReadFile(pendingPath); err == nil {
		var pm PendingMarker
		if json.Unmarshal(raw, &pm) == nil {
			dbSnap = pm.DBBackup
		}
	}
	if dbSnap == "" {
		matches, _ := filepath.Glob(filepath.Join(dataDir, "backups", "ark.db.*"))
		if len(matches) > 0 {
			sort.Strings(matches)
			dbSnap = matches[len(matches)-1]
		}
	}

	if dbSnap != "" {
		if backupDir, bErr := filepath.Abs(filepath.Join(dataDir, "backups")); bErr == nil {
			if absSnap, sErr := filepath.Abs(dbSnap); sErr != nil || !strings.HasPrefix(absSnap, backupDir+string(filepath.Separator)) {
				dbSnap = ""
			}
		}
	}

	failedBin := binPath + ".failed"
	_ = os.Remove(failedBin)
	_ = os.Rename(binPath, failedBin)
	if err := os.Rename(oldPath, binPath); err != nil {
		return fmt.Errorf("restore previous binary: %w", err)
	}

	if dbSnap != "" {
		if _, err := os.Stat(dbSnap); err == nil {
			dbPath := filepath.Join(dataDir, "ark.db")
			_ = os.Remove(dbPath + "-wal")
			_ = os.Remove(dbPath + "-shm")
			if _, err := copyFile(dbSnap, dbPath, 0600); err != nil {
				return fmt.Errorf("restore database snapshot: %w", err)
			}
		}
	}

	_ = os.Remove(pendingPath)
	_ = os.WriteFile(filepath.Join(dataDir, "update.rolledback"), []byte("Rolled back Ark binary and database snapshot."), 0644)
	return nil
}

// CheckAndRecoverOnStartup rolls back automatically if a previous update crashed before ConfirmHealthy.
func CheckAndRecoverOnStartup(binPath, dataDir string) (bool, error) {
	pendingPath := filepath.Join(dataDir, "update.pending")
	if _, err := os.Stat(pendingPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err := Rollback(binPath, dataDir); err != nil {
		return false, err
	}
	return true, nil
}

// HasRollbackAvailable reports whether a previous binary backup exists for rollback.
func HasRollbackAvailable(binPath string) bool {
	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return false
		}
		binPath = ResolveExecutablePath(exe)
	}
	_, err := os.Stat(binPath + ".old")
	return err == nil
}

// ConsumeRollbackNotice reads and removes the rollback banner notice if present.
func ConsumeRollbackNotice(dataDir string) string {
	p := filepath.Join(dataDir, "update.rolledback")
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	_ = os.Remove(p)
	return strings.TrimSpace(string(raw))
}

func copyFile(src, dst string, mode os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	_ = os.Remove(dst)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return dst, nil
}

// GitHubCommitInfo summarizes the latest commit on a branch relative to currentSHA.
type GitHubCommitInfo struct {
	Repo          string `json:"repo"`
	Branch        string `json:"branch"`
	CurrentCommit string `json:"current_commit"`
	CurrentShort  string `json:"current_short"`
	LatestSHA     string `json:"latest_sha"`
	LatestShort   string `json:"latest_short"`
	Message       string `json:"message"`
	Author        string `json:"author,omitempty"`
	Date          string `json:"date"`
	HTMLURL       string `json:"html_url,omitempty"`
	TarballURL    string `json:"tarball_url"`
	HasUpdate     bool   `json:"has_update"`
}

func commitsMatch(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if len(a) < len(b) {
		return strings.HasPrefix(b, a)
	}
	return strings.HasPrefix(a, b)
}

// CheckGitHubCommit queries the GitHub Commits API for the latest commit on branch (default "main").
func CheckGitHubCommit(ctx context.Context, client *http.Client, baseAPIURL, repo, branch, currentSHA string) (*GitHubCommitInfo, error) {
	if client == nil {
		client = sharedGitHubClient
	}
	if strings.TrimSpace(baseAPIURL) == "" {
		baseAPIURL = "https://api.github.com"
	}
	if strings.TrimSpace(repo) == "" {
		repo = DefaultGitHubRepo
	}
	if !IsValidRepo(repo) {
		return nil, fmt.Errorf("invalid GitHub repository %q (expected owner/repo)", repo)
	}
	if strings.TrimSpace(branch) == "" {
		branch = "main"
	}

	base := strings.TrimRight(baseAPIURL, "/")
	endpoint := fmt.Sprintf("%s/repos/%s/commits/%s", base, strings.Trim(repo, "/"), branch)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Ark-CommandCenter/"+ArkVersion)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact GitHub Commits API: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("branch %q not found on github.com/%s", branch, repo)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API status %d", resp.StatusCode)
	}

	var payload struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name string `json:"name"`
				Date string `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode GitHub commit: %w", err)
	}
	if strings.TrimSpace(payload.SHA) == "" {
		return nil, errors.New("GitHub API returned an empty commit SHA")
	}

	msg := strings.TrimSpace(strings.SplitN(payload.Commit.Message, "\n", 2)[0])
	date := strings.Split(payload.Commit.Author.Date, "T")[0]
	sha := strings.TrimSpace(payload.SHA)
	hasUpdate := !commitsMatch(currentSHA, sha)

	return &GitHubCommitInfo{
		Repo:          repo,
		Branch:        branch,
		CurrentCommit: currentSHA,
		CurrentShort:  ShortCommit(currentSHA),
		LatestSHA:     sha,
		LatestShort:   ShortCommit(sha),
		Message:       msg,
		Author:        strings.TrimSpace(payload.Commit.Author.Name),
		Date:          date,
		HTMLURL:       payload.HTMLURL,
		TarballURL:    fmt.Sprintf("%s/repos/%s/tarball/%s", base, strings.Trim(repo, "/"), sha),
		HasUpdate:     hasUpdate,
	}, nil
}

// DownloadAndApplyGitHubCommit downloads the commit source tarball, extracts it safely,
// builds ./cmd/ark with the local Go compiler, and stages the binary with a DB snapshot.
func DownloadAndApplyGitHubCommit(ctx context.Context, client *http.Client, info *GitHubCommitInfo, exePath, dataDir string) error {
	if info == nil || info.TarballURL == "" || info.LatestSHA == "" {
		return errors.New("missing commit tarball details")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return errors.New("Go compiler not found on PATH; install Go to update from commits")
	}
	if client == nil {
		client = sharedReleaseDownloadClient
	}

	stageDir, err := os.MkdirTemp("", "ark-commit-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	tarPath := filepath.Join(stageDir, "src.tar.gz")
	if err := downloadURLToFile(ctx, client, info.TarballURL, tarPath); err != nil {
		return fmt.Errorf("download commit tarball: %w", err)
	}

	srcDir := filepath.Join(stageDir, "src")
	if err := extractTarGzStripTop(tarPath, srcDir); err != nil {
		return fmt.Errorf("extract commit tarball: %w", err)
	}

	binName := "ark-new"
	if runtime.GOOS == "windows" {
		binName = "ark-new.exe"
	}
	newBin := filepath.Join(stageDir, binName)
	ldflags := fmt.Sprintf("-s -w -X ark/internal/update.ArkCommit=%s -X ark/internal/update.ArkVersion=%s", info.LatestSHA, ArkVersion)
	cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-ldflags="+ldflags, "-o", newBin, "./cmd/ark")
	cmd.Dir = srcDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build failed: %w: %s", err, strings.TrimSpace(string(out)))
	}

	fromLabel := ShortCommit(CurrentCommit())
	if fromLabel == "" {
		fromLabel = ArkVersion
	}
	return ApplyUpdate(exePath, newBin, dataDir, fromLabel, info.LatestShort)
}

func extractTarGzStripTop(tarGzPath, dstDir string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return err
	}
	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.ReplaceAll(hdr.Name, "\\", "/")
		idx := strings.IndexByte(name, '/')
		if idx < 0 {
			continue
		}
		rel := strings.TrimLeft(name[idx+1:], "/")
		if rel == "" {
			continue
		}
		cleanRel := filepath.Clean(filepath.FromSlash(rel))
		if cleanRel == "." || strings.HasPrefix(cleanRel, "..") || filepath.IsAbs(cleanRel) {
			return fmt.Errorf("unsafe path in tarball: %s", hdr.Name)
		}
		target := filepath.Join(absDst, cleanRel)
		if !strings.HasPrefix(target, absDst+string(filepath.Separator)) {
			return fmt.Errorf("tarball entry escapes target dir: %s", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0755)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, io.LimitReader(tr, maxReleaseDownloadBytes)); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

const maxReleaseDownloadBytes = 256 << 20 // 256 MiB cap for source tarball downloads

func downloadURLToFile(ctx context.Context, client *http.Client, rawURL, dst string) error {
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return fmt.Errorf("unsupported download URL scheme: %s", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Ark-CommandCenter/"+ArkVersion)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}

	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()

	n, err := io.Copy(f, io.LimitReader(resp.Body, maxReleaseDownloadBytes+1))
	if err != nil {
		return err
	}
	if n > maxReleaseDownloadBytes {
		_ = os.Remove(dst)
		return fmt.Errorf("update download exceeded %d byte limit", maxReleaseDownloadBytes)
	}
	return nil
}
