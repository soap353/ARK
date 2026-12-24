package apps

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseManifest_Valid(t *testing.T) {
	yamlData := `
version: 1
id: kiwix
name: Library
category: knowledge
image: ghcr.io/kiwix/kiwix-serve:3.7.0
command: ["--urlRootLocation", "/a/kiwix", "/data/zim"]
port: 8080
proxy: path
volumes: ["zim:/data/zim:ro"]
healthcheck: /
lan: read
`
	m, err := ParseManifest(strings.NewReader(yamlData))
	if err != nil {
		t.Fatalf("unexpected error parsing valid manifest: %v", err)
	}
	if m.ID != "kiwix" || m.Name != "Library" || m.Category != "knowledge" {
		t.Errorf("unexpected manifest fields: %+v", m)
	}
	if m.Port != 8080 {
		t.Errorf("expected port 8080, got %d", m.Port)
	}
	if m.Proxy != "path" || m.Lan != "read" {
		t.Errorf("expected proxy: path, lan: read, got proxy: %s, lan: %s", m.Proxy, m.Lan)
	}
}

func TestParseManifest_Defaults(t *testing.T) {
	yamlData := `
version: 1
id: minimal-app
name: Minimal
category: tools
image: alpine:latest
port: 80
`
	m, err := ParseManifest(strings.NewReader(yamlData))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.Proxy != "path" {
		t.Errorf("expected default proxy 'path', got %q", m.Proxy)
	}
	if m.Lan != "read" {
		t.Errorf("expected default lan 'read', got %q", m.Lan)
	}
}

func TestParseManifest_Invalid(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{"invalid version", `version: 0\nid: test\nname: Test\ncategory: tools\nimage: img\nport: 80`},
		{"missing id", `version: 1\nname: Test\ncategory: tools\nimage: img\nport: 80`},
		{"invalid id", `version: 1\nid: "Invalid ID!"\nname: Test\ncategory: tools\nimage: img\nport: 80`},
		{"missing name", `version: 1\nid: test\ncategory: tools\nimage: img\nport: 80`},
		{"invalid category", `version: 1\nid: test\nname: Test\ncategory: unknown_cat\nimage: img\nport: 80`},
		{"missing image", `version: 1\nid: test\nname: Test\ncategory: tools\nport: 80`},
		{"invalid port", `version: 1\nid: test\nname: Test\ncategory: tools\nimage: img\nport: 70000`},
		{"invalid proxy", `version: 1\nid: test\nname: Test\ncategory: tools\nimage: img\nport: 80\nproxy: invalid`},
		{"invalid lan", `version: 1\nid: test\nname: Test\ncategory: tools\nimage: img\nport: 80\nlan: secret`},
		{"invalid volume mode", `version: 1\nid: test\nname: Test\ncategory: tools\nimage: img\nport: 80\nvolumes: ["a:b:invalid"]`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseManifest(strings.NewReader(strings.ReplaceAll(tc.yaml, `\n`, "\n")))
			if err == nil {
				t.Errorf("expected error for case %q, but got nil", tc.name)
			}
		})
	}
}

func TestResolveBinds(t *testing.T) {
	tmpDir := t.TempDir()
	m := &AppManifest{
		Volumes: []string{
			"zim:/data/zim:ro",
			"notes:/data:rw",
			"ark-qdrant:/qdrant/storage:rw",
		},
	}
	binds := m.ResolveBinds(tmpDir)
	if len(binds) != 3 {
		t.Fatalf("expected 3 binds, got %d", len(binds))
	}

	expectedZim := filepath.Join(tmpDir, "zim") + ":/data/zim:ro"
	if binds[0] != expectedZim {
		t.Errorf("expected bind %q, got %q", expectedZim, binds[0])
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "zim")); os.IsNotExist(err) {
		t.Errorf("expected data subdirectory to be created")
	}

	if binds[2] != "ark-qdrant:/qdrant/storage:rw" {
		t.Errorf("named volume should be preserved as-is, got %q", binds[2])
	}
}

func TestCatalogManifests(t *testing.T) {
	catalogDir := filepath.Join("..", "..", "catalog")
	manifests, err := LoadAllManifests(catalogDir)
	if err != nil {
		t.Fatalf("failed to load catalog manifests: %v", err)
	}
	if len(manifests) < 7 {
		t.Errorf("expected at least 7 catalog apps, found %d", len(manifests))
	}

	expectedApps := map[string]bool{
		"maps":           false,
		"cyberchef":      false,
		"flatnotes":      false,
		"convertx":       false,
		"druglabels":     false,
		"kolibri":        false,
		"libretranslate": false,
		"meshtastic":     false,
		"network":        false,
		"calendar":       false,
	}

	byID := make(map[string]*AppManifest, len(manifests))
	for _, m := range manifests {
		expectedApps[m.ID] = true
		byID[m.ID] = m
	}

	for id, found := range expectedApps {
		if !found {
			t.Errorf("expected catalog app %q was not found or failed validation", id)
		}
	}

	// Spot-check block lists, nested env maps, and integer fields.
	mapsApp := byID["maps"]
	wantCmd := []string{"serve", "/data/maps", "--cors=*", "--public-url=/a/maps"}
	if !reflect.DeepEqual(mapsApp.Command, wantCmd) {
		t.Errorf("maps command: got %v, want %v", mapsApp.Command, wantCmd)
	}
	if !reflect.DeepEqual(mapsApp.Volumes, []string{"maps:/data/maps:ro"}) {
		t.Errorf("maps volumes: got %v", mapsApp.Volumes)
	}
	if mapsApp.OpenURL != "/maps" || mapsApp.MemoryMB != 256 {
		t.Errorf("maps open_url/memory_mb: got %q / %d", mapsApp.OpenURL, mapsApp.MemoryMB)
	}

	cx := byID["convertx"]
	if cx.Env["ALLOW_UNAUTHENTICATED"] != "true" || cx.Env["JWT_SECRET"] != "ark-local-convertx-secret" {
		t.Errorf("convertx env mismatch: %+v", cx.Env)
	}

	fn := byID["flatnotes"]
	if fn.Env["FLATNOTES_PATH"] != "/data" || fn.Env["FLATNOTES_AUTH_TYPE"] != "none" || fn.Lan != "admin" {
		t.Errorf("flatnotes env/lan mismatch: env=%+v lan=%q", fn.Env, fn.Lan)
	}

	lt := byID["libretranslate"]
	if lt.Env["LT_HOST"] != "0.0.0.0" || lt.Env["LT_PORT"] != "5000" || lt.MemoryMB != 2048 {
		t.Errorf("libretranslate mismatch: env=%+v memory_mb=%d", lt.Env, lt.MemoryMB)
	}
}

func TestParseManifest_YAMLFeatures(t *testing.T) {
	yamlData := strings.Join([]string{
		"---",
		"# Full line comment",
		"version: 2 # inline comment",
		"id: test_app-1",
		"name: \"Ark \\\"Quotes\\\"\\nLine2\\tEnd\"",
		"category: tools",
		"description: 'It''s a # hash & colon: value'",
		"icon: null",
		"open_path: ~",
		"open_url: http://localhost:8080/ui#top",
		"image: ghcr.io/org/app:1.2.3 # image tag",
		"command: [\"--flag=a, b\", 'c # d', plain]",
		"port: 8080",
		"host_port: 18080",
		"proxy: path",
		"volumes:",
		"  # comment inside list",
		"  - \"data:/data:rw\" # rw mount",
		"",
		"  - 'logs:/logs:ro'",
		"env:",
		"  # env comment",
		"  FOO: \"bar\\nbaz\"",
		"  EMPTY:",
		"  PLAIN: hello world # trailing",
		"  SINGLE: 'it''s'",
		"unknown_key: ignored",
		"unknown_block:",
		"  - ignored-item",
		"  nested: ignored",
		"healthcheck: /health",
		"lan: admin",
		"memory_mb: 512",
		"...",
	}, "\r\n")

	m, err := ParseManifest(strings.NewReader(yamlData))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.Version != 2 || m.ID != "test_app-1" || m.Port != 8080 || m.HostPort != 18080 || m.MemoryMB != 512 {
		t.Errorf("numeric/id mismatch: %+v", m)
	}
	if m.Name != "Ark \"Quotes\"\nLine2\tEnd" {
		t.Errorf("name escape mismatch: %q", m.Name)
	}
	if m.Description != "It's a # hash & colon: value" {
		t.Errorf("description mismatch: %q", m.Description)
	}
	if m.Icon != "" || m.OpenPath != "" {
		t.Errorf("expected empty icon/open_path, got %q/%q", m.Icon, m.OpenPath)
	}
	if m.OpenURL != "http://localhost:8080/ui#top" {
		t.Errorf("open_url hash stripped incorrectly: %q", m.OpenURL)
	}
	wantCmd := []string{"--flag=a, b", "c # d", "plain"}
	if !reflect.DeepEqual(m.Command, wantCmd) {
		t.Errorf("command mismatch: got %v, want %v", m.Command, wantCmd)
	}
	wantVols := []string{"data:/data:rw", "logs:/logs:ro"}
	if !reflect.DeepEqual(m.Volumes, wantVols) {
		t.Errorf("volumes mismatch: got %v, want %v", m.Volumes, wantVols)
	}
	wantEnv := map[string]string{
		"FOO":    "bar\nbaz",
		"EMPTY":  "",
		"PLAIN":  "hello world",
		"SINGLE": "it's",
	}
	if !reflect.DeepEqual(m.Env, wantEnv) {
		t.Errorf("env mismatch: got %+v, want %+v", m.Env, wantEnv)
	}
}

func TestParseManifest_EmptyInlineCollections(t *testing.T) {
	yamlData := `
version: 1
id: empty-cols
name: Empty Collections
category: tools
image: alpine:latest
command: []
volumes: []
env: {}
port: 8080
`
	m, err := ParseManifest(strings.NewReader(yamlData))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(m.Command) != 0 || len(m.Volumes) != 0 || len(m.Env) != 0 {
		t.Errorf("expected empty collections, got cmd=%v vols=%v env=%v", m.Command, m.Volumes, m.Env)
	}
}

func TestParseManifest_InvalidSyntax(t *testing.T) {
	tests := []struct {
		name string
		yaml string
	}{
		{"empty input", ""},
		{"missing colon", "version 1\nid: test"},
		{"unexpected indent", "  version: 1"},
		{"tab indent", "version: 1\nenv:\n\tFOO: bar"},
		{"invalid int", "version: abc\nid: test\nname: T\ncategory: tools\nimage: img\nport: 80"},
		{"unterminated double quote", "version: 1\nid: \"unterminated\nname: T\ncategory: tools\nimage: img\nport: 80"},
		{"unterminated single quote", "version: 1\nid: 'unterminated\nname: T\ncategory: tools\nimage: img\nport: 80"},
		{"bad escape", "version: 1\nid: test\nname: \"\\q\"\ncategory: tools\nimage: img\nport: 80"},
		{"trailing after quote", "version: 1\nid: test\nname: \"ok\" junk\ncategory: tools\nimage: img\nport: 80"},
		{"unclosed inline list", "version: 1\nid: test\nname: T\ncategory: tools\nimage: img\ncommand: [a, b\nport: 80"},
		{"trailing comma inline list", "version: 1\nid: test\nname: T\ncategory: tools\nimage: img\ncommand: [a,]\nport: 80"},
		{"bad block list item", "version: 1\nid: test\nname: T\ncategory: tools\nimage: img\ncommand:\n  not-a-list\nport: 80"},
		{"bad env entry", "version: 1\nid: test\nname: T\ncategory: tools\nimage: img\nenv:\n  - not-a-map\nport: 80"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseManifest(strings.NewReader(tc.yaml)); err == nil {
				t.Errorf("expected error for %q, got nil", tc.name)
			}
		})
	}
}
