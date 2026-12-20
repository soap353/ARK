package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ValidCategories defines the allowed category values for Ark modules.
var ValidCategories = map[string]bool{
	"knowledge": true,
	"maps":      true,
	"media":     true,
	"ai":        true,
	"tools":     true,
	"education": true,
	"medical":   true,
}

var idRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// AppManifest represents an app.yaml specification for an Ark module.
type AppManifest struct {
	Version     int               `yaml:"version"`
	ID          string            `yaml:"id"`
	Name        string            `yaml:"name"`
	Category    string            `yaml:"category"`
	Description string            `yaml:"description,omitempty"`
	Icon        string            `yaml:"icon,omitempty"`
	Image       string            `yaml:"image"`
	Command     []string          `yaml:"command,omitempty"`
	Port        int               `yaml:"port"`
	HostPort    int               `yaml:"host_port,omitempty"` // optional fixed host port (1024-65535)
	Proxy       string            `yaml:"proxy"` // "path" (default) or "port"
	OpenPath    string            `yaml:"open_path,omitempty"`
	OpenURL     string            `yaml:"open_url,omitempty"`
	Volumes     []string          `yaml:"volumes,omitempty"`
	Env         map[string]string `yaml:"env,omitempty"`
	Healthcheck string            `yaml:"healthcheck,omitempty"`
	Lan         string            `yaml:"lan"` // "read" (default) or "admin"
	Compose     string            `yaml:"compose,omitempty"`
	MemoryMB    int               `yaml:"memory_mb,omitempty"` // hard container RAM cap (0 = unlimited)

	// Dir is set to the directory containing the app.yaml file
	Dir string `yaml:"-"`
}

// ParseManifest parses an AppManifest from an io.Reader and validates it.
func ParseManifest(r io.Reader) (*AppManifest, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read app manifest yaml: %w", err)
	}
	var m AppManifest
	if err := decodeManifestYAML(raw, &m); err != nil {
		return nil, fmt.Errorf("failed to decode app manifest yaml: %w", err)
	}

	// Apply defaults
	if m.Proxy == "" {
		m.Proxy = "path"
	}
	if m.Lan == "" {
		m.Lan = "read"
	}

	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// decodeManifestYAML parses the YAML subset used by Ark AppManifest files.
func decodeManifestYAML(data []byte, m *AppManifest) error {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		rawLine := strings.TrimSuffix(lines[i], "\r")
		if strings.TrimSpace(rawLine) == "" || strings.HasPrefix(strings.TrimSpace(rawLine), "#") {
			continue
		}
		line := stripYAMLComment(rawLine)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "---" || trimmed == "..." {
			continue
		}

		indent, err := countIndent(line)
		if err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}
		if indent != 0 {
			return fmt.Errorf("line %d: unexpected indentation", i+1)
		}

		key, rawVal, ok := splitYAMLKeyValue(trimmed)
		if !ok {
			return fmt.Errorf("line %d: expected 'key: value'", i+1)
		}

		switch key {
		case "version":
			v, err := parseYAMLInt(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'version': %w", i+1, err)
			}
			m.Version = v
		case "port":
			v, err := parseYAMLInt(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'port': %w", i+1, err)
			}
			m.Port = v
		case "host_port":
			v, err := parseYAMLInt(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'host_port': %w", i+1, err)
			}
			m.HostPort = v
		case "memory_mb":
			v, err := parseYAMLInt(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'memory_mb': %w", i+1, err)
			}
			m.MemoryMB = v
		case "id":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'id': %w", i+1, err)
			}
			m.ID = v
		case "name":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'name': %w", i+1, err)
			}
			m.Name = v
		case "category":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'category': %w", i+1, err)
			}
			m.Category = v
		case "description":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'description': %w", i+1, err)
			}
			m.Description = v
		case "icon":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'icon': %w", i+1, err)
			}
			m.Icon = v
		case "image":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'image': %w", i+1, err)
			}
			m.Image = v
		case "proxy":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'proxy': %w", i+1, err)
			}
			m.Proxy = v
		case "open_path":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'open_path': %w", i+1, err)
			}
			m.OpenPath = v
		case "open_url":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'open_url': %w", i+1, err)
			}
			m.OpenURL = v
		case "healthcheck":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'healthcheck': %w", i+1, err)
			}
			m.Healthcheck = v
		case "lan":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'lan': %w", i+1, err)
			}
			m.Lan = v
		case "compose":
			v, err := parseYAMLScalar(rawVal)
			if err != nil {
				return fmt.Errorf("line %d: field 'compose': %w", i+1, err)
			}
			m.Compose = v
		case "command":
			items, next, err := parseYAMLListField(rawVal, lines, i)
			if err != nil {
				return fmt.Errorf("field 'command': %w", err)
			}
			m.Command = items
			i = next
		case "volumes":
			items, next, err := parseYAMLListField(rawVal, lines, i)
			if err != nil {
				return fmt.Errorf("field 'volumes': %w", err)
			}
			m.Volumes = items
			i = next
		case "env":
			envMap, next, err := parseYAMLMapField(rawVal, lines, i)
			if err != nil {
				return fmt.Errorf("field 'env': %w", err)
			}
			m.Env = envMap
			i = next
		default:
			if rawVal == "" {
				for i+1 < len(lines) {
					nextRaw := strings.TrimSuffix(lines[i+1], "\r")
					nextTrim := strings.TrimSpace(nextRaw)
					if nextTrim == "" || strings.HasPrefix(nextTrim, "#") {
						i++
						continue
					}
					nextIndent, err := countIndent(nextRaw)
					if err != nil || nextIndent == 0 {
						break
					}
					i++
				}
			}
		}
	}
	return nil
}

func parseYAMLListField(rawVal string, lines []string, start int) ([]string, int, error) {
	if rawVal != "" {
		if !strings.HasPrefix(rawVal, "[") {
			return nil, start, fmt.Errorf("line %d: expected list value", start+1)
		}
		items, err := parseYAMLInlineList(rawVal)
		if err != nil {
			return nil, start, fmt.Errorf("line %d: %w", start+1, err)
		}
		return items, start, nil
	}

	var items []string
	i := start
	for i+1 < len(lines) {
		nextRaw := strings.TrimSuffix(lines[i+1], "\r")
		if strings.TrimSpace(nextRaw) == "" || strings.HasPrefix(strings.TrimSpace(nextRaw), "#") {
			i++
			continue
		}
		nextLine := stripYAMLComment(nextRaw)
		nextTrim := strings.TrimSpace(nextLine)
		if nextTrim == "" {
			i++
			continue
		}
		indent, err := countIndent(nextLine)
		if err != nil {
			return nil, i + 1, fmt.Errorf("line %d: %w", i+2, err)
		}
		if indent == 0 {
			break
		}
		if nextTrim != "-" && !strings.HasPrefix(nextTrim, "- ") && !strings.HasPrefix(nextTrim, "-\t") {
			return nil, i + 1, fmt.Errorf("line %d: expected list item starting with '-'", i+2)
		}
		itemRaw := strings.TrimSpace(strings.TrimPrefix(nextTrim, "-"))
		item, err := parseYAMLScalar(itemRaw)
		if err != nil {
			return nil, i + 1, fmt.Errorf("line %d: %w", i+2, err)
		}
		items = append(items, item)
		i++
	}
	return items, i, nil
}

func parseYAMLMapField(rawVal string, lines []string, start int) (map[string]string, int, error) {
	if rawVal != "" {
		if rawVal == "{}" {
			return map[string]string{}, start, nil
		}
		return nil, start, fmt.Errorf("line %d: expected nested map", start+1)
	}

	var out map[string]string
	i := start
	for i+1 < len(lines) {
		nextRaw := strings.TrimSuffix(lines[i+1], "\r")
		if strings.TrimSpace(nextRaw) == "" || strings.HasPrefix(strings.TrimSpace(nextRaw), "#") {
			i++
			continue
		}
		nextLine := stripYAMLComment(nextRaw)
		nextTrim := strings.TrimSpace(nextLine)
		if nextTrim == "" {
			i++
			continue
		}
		indent, err := countIndent(nextLine)
		if err != nil {
			return nil, i + 1, fmt.Errorf("line %d: %w", i+2, err)
		}
		if indent == 0 {
			break
		}
		k, vRaw, ok := splitYAMLKeyValue(nextTrim)
		if !ok {
			return nil, i + 1, fmt.Errorf("line %d: expected 'KEY: value'", i+2)
		}
		v, err := parseYAMLScalar(vRaw)
		if err != nil {
			return nil, i + 1, fmt.Errorf("line %d: %w", i+2, err)
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[k] = v
		i++
	}
	return out, i, nil
}

func countIndent(line string) (int, error) {
	n := 0
	for n < len(line) {
		switch line[n] {
		case ' ':
			n++
		case '\t':
			return 0, errors.New("tabs are not allowed for YAML indentation")
		default:
			return n, nil
		}
	}
	return n, nil
}

func stripYAMLComment(s string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
			} else if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t")
		}
	}
	return strings.TrimRight(s, " \t")
}

func splitYAMLKeyValue(line string) (string, string, bool) {
	for i := 0; i < len(line); i++ {
		if line[i] == ':' && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
			key := strings.TrimSpace(line[:i])
			if key == "" {
				return "", "", false
			}
			val := strings.TrimSpace(line[i+1:])
			return key, val, true
		}
	}
	return "", "", false
}

func parseYAMLInt(s string) (int, error) {
	if s == "" || s == "null" || s == "~" {
		return 0, nil
	}
	v, err := parseYAMLScalar(s)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid integer %q", v)
	}
	return n, nil
}

func parseYAMLScalar(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" || s == "~" {
		return "", nil
	}
	if strings.HasPrefix(s, `"`) {
		return parseDoubleQuoted(s)
	}
	if strings.HasPrefix(s, `'`) {
		return parseSingleQuoted(s)
	}
	return s, nil
}

func parseDoubleQuoted(s string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			if i+1 >= len(s) {
				return "", errors.New("unterminated escape sequence in double-quoted string")
			}
			i++
			switch s[i] {
			case '"', '\\', '/':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				return "", fmt.Errorf("unsupported escape sequence \\%c in double-quoted string", s[i])
			}
			continue
		}
		if c == '"' {
			if strings.TrimSpace(s[i+1:]) != "" {
				return "", errors.New("unexpected trailing characters after double-quoted string")
			}
			return b.String(), nil
		}
		b.WriteByte(c)
	}
	return "", errors.New("unterminated double-quoted string")
}

func parseSingleQuoted(s string) (string, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				b.WriteByte('\'')
				i++
				continue
			}
			if strings.TrimSpace(s[i+1:]) != "" {
				return "", errors.New("unexpected trailing characters after single-quoted string")
			}
			return b.String(), nil
		}
		b.WriteByte(c)
	}
	return "", errors.New("unterminated single-quoted string")
}

func parseYAMLInlineList(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("invalid inline list %q", s)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []string{}, nil
	}

	var items []string
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if quote != 0 {
			if quote == '"' {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
			} else if c == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ',' {
			part := strings.TrimSpace(inner[start:i])
			if part == "" {
				return nil, fmt.Errorf("empty element in inline list %q", s)
			}
			val, err := parseYAMLScalar(part)
			if err != nil {
				return nil, err
			}
			items = append(items, val)
			start = i + 1
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quoted string in inline list")
	}
	last := strings.TrimSpace(inner[start:])
	if last == "" {
		return nil, fmt.Errorf("trailing comma in inline list %q", s)
	}
	val, err := parseYAMLScalar(last)
	if err != nil {
		return nil, err
	}
	items = append(items, val)
	return items, nil
}

// LoadManifest loads and validates an AppManifest from a file path.
func LoadManifest(filePath string) (*AppManifest, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open manifest file: %w", err)
	}
	defer f.Close()

	m, err := ParseManifest(f)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest at %s: %w", filePath, err)
	}
	m.Dir = filepath.Dir(filePath)
	return m, nil
}

// LoadAllManifests scans a directory (e.g. catalog/ or ArkData/apps/) for subdirectories with app.yaml.
func LoadAllManifests(baseDir string) ([]*AppManifest, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s: %w", baseDir, err)
	}

	var manifests []*AppManifest
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		yamlPath := filepath.Join(baseDir, entry.Name(), "app.yaml")
		if _, err := os.Stat(yamlPath); err == nil {
			m, err := LoadManifest(yamlPath)
			if err != nil {
				return nil, err
			}
			manifests = append(manifests, m)
		}
	}
	return manifests, nil
}

// LoadManifestFS loads and validates an AppManifest from an embedded or virtual fs.FS.
func LoadManifestFS(fsys fs.FS, filePath string) (*AppManifest, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open embedded manifest %s: %w", filePath, err)
	}
	defer f.Close()

	m, err := ParseManifest(f)
	if err != nil {
		return nil, fmt.Errorf("invalid embedded manifest %s: %w", filePath, err)
	}
	return m, nil
}

// LoadAllManifestsFS scans an fs.FS root (e.g. embedded catalog.FS) for <id>/app.yaml manifests.
func LoadAllManifestsFS(fsys fs.FS) ([]*AppManifest, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("failed to read embedded catalog: %w", err)
	}
	var manifests []*AppManifest
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		yamlPath := entry.Name() + "/app.yaml"
		if _, err := fs.Stat(fsys, yamlPath); err == nil {
			m, err := LoadManifestFS(fsys, yamlPath)
			if err != nil {
				return nil, err
			}
			manifests = append(manifests, m)
		}
	}
	return manifests, nil
}

// Validate checks that all required fields are present and valid according to Ark specs.
func (m *AppManifest) Validate() error {
	if m.Version <= 0 {
		return errors.New("field 'version' must be a positive integer")
	}

	if strings.TrimSpace(m.ID) == "" {
		return errors.New("field 'id' is required")
	}
	if !idRegex.MatchString(m.ID) {
		return fmt.Errorf("field 'id' (%q) must be alphanumeric with lowercase letters, numbers, hyphens, or underscores", m.ID)
	}

	if strings.TrimSpace(m.Name) == "" {
		return errors.New("field 'name' is required")
	}

	if strings.TrimSpace(m.Category) == "" {
		return errors.New("field 'category' is required")
	}
	if !ValidCategories[m.Category] {
		return fmt.Errorf("field 'category' (%q) must be one of: knowledge, maps, media, ai, tools, education, medical", m.Category)
	}

	if strings.TrimSpace(m.Image) == "" && strings.TrimSpace(m.Compose) == "" {
		return errors.New("either 'image' or 'compose' is required")
	}

	if m.Port < 1 || m.Port > 65535 {
		return fmt.Errorf("field 'port' (%d) must be between 1 and 65535", m.Port)
	}

	if m.Proxy != "path" && m.Proxy != "port" {
		return fmt.Errorf("field 'proxy' (%q) must be 'path' or 'port'", m.Proxy)
	}

	if m.Lan != "read" && m.Lan != "admin" {
		return fmt.Errorf("field 'lan' (%q) must be 'read' or 'admin'", m.Lan)
	}

	for _, v := range m.Volumes {
		parts := strings.Split(v, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return fmt.Errorf("invalid volume specification %q: expected format host:container[:ro|rw]", v)
		}
		if len(parts) == 3 && parts[2] != "ro" && parts[2] != "rw" {
			return fmt.Errorf("invalid volume mode %q in %q: must be 'ro' or 'rw'", parts[2], v)
		}
	}

	return nil
}

// IsValidAppID reports whether id matches the safe Ark app ID format (no path traversal).
func IsValidAppID(id string) bool {
	return id != "" && idRegex.MatchString(id)
}

// ResolveBinds converts volume specs (e.g. "zim:/data/zim:ro") into host absolute paths relative to dataDir.
func (m *AppManifest) ResolveBinds(dataDir string) []string {
	hostBase := strings.TrimSpace(os.Getenv("ARK_HOST_DATA_DIR"))
	binds := make([]string, 0, len(m.Volumes))
	for _, v := range m.Volumes {
		parts := strings.Split(v, ":")
		if len(parts) < 2 {
			continue
		}
		hostPart := parts[0]
		containerPart := parts[1]
		mode := "rw"
		if len(parts) == 3 {
			mode = parts[2]
		}

		// If hostPart is already an absolute path or named volume
		var resolvedHost string
		if filepath.IsAbs(hostPart) || strings.HasPrefix(hostPart, "/") || strings.HasPrefix(hostPart, "\\") {
			resolvedHost = hostPart
		} else if strings.HasPrefix(hostPart, "ark-") {
			// Named docker volume like ark-qdrant
			resolvedHost = hostPart
		} else {
			cleanSub := filepath.Clean(hostPart)
			if cleanSub == ".." || strings.HasPrefix(cleanSub, ".."+string(filepath.Separator)) {
				continue
			}
			// Ensure subfolder exists inside the accessible dataDir
			_ = os.MkdirAll(filepath.Join(dataDir, cleanSub), 0755)
			if hostBase != "" {
				resolvedHost = joinHostBindPath(hostBase, cleanSub)
			} else {
				joined := filepath.Join(dataDir, cleanSub)
				if abs, err := filepath.Abs(joined); err == nil {
					resolvedHost = abs
				} else {
					resolvedHost = joined
				}
			}
		}

		binds = append(binds, fmt.Sprintf("%s:%s:%s", resolvedHost, containerPart, mode))
	}
	return binds
}

func joinHostBindPath(base, sub string) string {
	// Handle Windows drive paths (e.g. C:\Users\...) even when Ark runs inside a Linux container.
	if len(base) >= 2 && base[1] == ':' {
		cleanSub := strings.ReplaceAll(strings.Trim(sub, `\/`), `/`, `\`)
		return strings.TrimRight(base, `\/`) + `\` + cleanSub
	}
	return strings.TrimRight(base, `/`) + `/` + strings.TrimPrefix(filepath.ToSlash(sub), `/`)
}

// SanitizeCustomAppID converts user-provided names/IDs into a safe lowercase container ID slug.
func SanitizeCustomAppID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "-")
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), "-_")
	if !idRegex.MatchString(out) || len(out) < 2 || len(out) > 41 {
		return ""
	}
	return out
}

// SaveCustomManifest stores a custom container definition under <dataDir>/custom_apps/<id>.json.
func SaveCustomManifest(dataDir string, m *AppManifest) error {
	if dataDir == "" || m == nil || !IsValidAppID(m.ID) {
		return fmt.Errorf("invalid custom app manifest")
	}
	dir := filepath.Join(dataDir, "custom_apps")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, m.ID+".json"), raw, 0644)
}

// LoadCustomManifests reads all user-added custom container manifests from <dataDir>/custom_apps.
func LoadCustomManifests(dataDir string) []*AppManifest {
	if dataDir == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "custom_apps"))
	if err != nil {
		return nil
	}
	var out []*AppManifest
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if m, err := LoadCustomManifest(dataDir, strings.TrimSuffix(e.Name(), ".json")); err == nil && m.ID != "" {
			out = append(out, m)
		}
	}
	return out
}

// LoadCustomManifest loads one custom manifest by appID if it exists.
func LoadCustomManifest(dataDir, appID string) (*AppManifest, error) {
	if dataDir == "" || !IsValidAppID(appID) {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "custom_apps", appID+".json"))
	if err != nil {
		return nil, err
	}
	var m AppManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// DeleteCustomManifest deletes a user-added custom container manifest from disk.
func DeleteCustomManifest(dataDir, appID string) error {
	if dataDir == "" || !IsValidAppID(appID) {
		return nil
	}
	err := os.Remove(filepath.Join(dataDir, "custom_apps", appID+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
