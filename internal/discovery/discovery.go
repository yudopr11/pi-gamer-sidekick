package discovery

import (
	"bufio"
	"bytes"
	cryptorand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ToolInfo describes a Pi built-in or extension tool selectable by the user.
type ToolInfo struct {
	Name           string
	Description    string
	DefaultEnabled bool
}

// SkillInfo describes a discovered Pi skill (SKILL.md).
type SkillInfo struct {
	Name        string
	Description string
	FilePath    string
}

// MCPServerInfo describes a configured MCP server from Pi's mcp.json.
type MCPServerInfo struct {
	Name           string
	Description    string
	Transport      string
	DefaultEnabled bool
}

// ExtensionInfo describes a discovered Pi extension (from ~/.pi/agent/extensions or packages).
type ExtensionInfo struct {
	Name           string
	Source         string
	Description    string
	Paths          []string
	DefaultEnabled bool
}

// Catalog holds all resources discovered from an existing Pi installation.
type Catalog struct {
	Tools      []ToolInfo
	Extensions []ExtensionInfo
	Skills     []SkillInfo
	MCPServers []MCPServerInfo
}

// Selection records which tools, extensions, skills, and MCP servers the user enabled.
type Selection struct {
	Tools      map[string]bool `json:"tools"`
	Extensions map[string]bool `json:"extensions"`
	Skills     map[string]bool `json:"skills"`
	MCPServers map[string]bool `json:"mcp_servers"`
}

// LaunchOptions controls non-resource flags passed to `pi --mode rpc`.
type LaunchOptions struct {
	ExtensionPath string
	NoSession     bool
	Model         string
}

// DefaultAgentDir returns the user's Pi agent directory (~/.pi/agent or PI_CODING_AGENT_DIR).
func DefaultAgentDir() string {
	if env := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// DefaultTools returns Pi's built-in tools in display order.
func DefaultTools() []ToolInfo {
	return []ToolInfo{
		{Name: "read", Description: "Read files and images", DefaultEnabled: true},
		{Name: "bash", Description: "Run shell commands", DefaultEnabled: false},
		{Name: "powershell", Description: "Run PowerShell commands", DefaultEnabled: false},
		{Name: "edit", Description: "Edit files", DefaultEnabled: false},
		{Name: "write", Description: "Write files", DefaultEnabled: false},
		{Name: "grep", Description: "Search file contents", DefaultEnabled: false},
		{Name: "find", Description: "Find files by glob", DefaultEnabled: false},
		{Name: "ls", Description: "List directories", DefaultEnabled: false},
		{Name: "codemode", Description: "Batch tool scripts", DefaultEnabled: false},
		{Name: "tool_search", Description: "Load deferred tools", DefaultEnabled: false},
	}
}

// DefaultSelection builds an initial Selection from a discovered Catalog.
func DefaultSelection(cat Catalog) Selection {
	sel := Selection{
		Tools:      make(map[string]bool, len(cat.Tools)),
		Extensions: make(map[string]bool, len(cat.Extensions)),
		Skills:     make(map[string]bool, len(cat.Skills)),
		MCPServers: make(map[string]bool, len(cat.MCPServers)),
	}
	for _, t := range cat.Tools {
		if t.DefaultEnabled {
			sel.Tools[t.Name] = true
		}
	}
	for _, ext := range cat.Extensions {
		if ext.DefaultEnabled {
			sel.Extensions[ext.Name] = true
		}
	}
	for _, s := range cat.Skills {
		if s.Name == "gaming-companion" {
			sel.Skills[s.Name] = true
		}
	}
	for _, m := range cat.MCPServers {
		if m.DefaultEnabled {
			sel.MCPServers[m.Name] = true
		}
	}
	return sel
}

// Discover scans agentDir (and any extra skill roots) for Pi skills and MCP servers.
func Discover(agentDir string, extraSkillDirs ...string) (Catalog, error) {
	cat := Catalog{
		Tools: DefaultTools(),
	}

	skillDirs := make([]string, 0, 1+len(extraSkillDirs))
	if strings.TrimSpace(agentDir) != "" {
		skillDirs = append(skillDirs, filepath.Join(agentDir, "skills"))
	}
	for _, dir := range extraSkillDirs {
		if strings.TrimSpace(dir) != "" {
			skillDirs = append(skillDirs, dir)
		}
	}

	skillByName := make(map[string]SkillInfo)
	for _, root := range skillDirs {
		for _, sk := range scanSkills(root) {
			skillByName[sk.Name] = sk
		}
	}
	cat.Skills = make([]SkillInfo, 0, len(skillByName))
	for _, sk := range skillByName {
		cat.Skills = append(cat.Skills, sk)
	}
	sort.Slice(cat.Skills, func(i, j int) bool {
		return cat.Skills[i].Name < cat.Skills[j].Name
	})

	if strings.TrimSpace(agentDir) != "" {
		cat.Extensions = discoverExtensions(agentDir)
		mcpServers, err := loadMCPServers(filepath.Join(agentDir, "mcp.json"))
		if err != nil {
			return cat, err
		}
		cat.MCPServers = mcpServers
	}

	return cat, nil
}

func closeQuietly(c interface{ Close() error }) {
	if c == nil {
		return
	}
	if err := c.Close(); err != nil {
		_ = err
	}
}

func readFileScoped(path string) ([]byte, error) {
	clean := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return nil, err
	}
	defer closeQuietly(root)
	data, err := root.ReadFile(filepath.Base(clean))
	return data, err
}

func openFileScoped(path string, flag int, perm fs.FileMode) (*os.File, *os.Root, error) {
	clean := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return nil, nil, err
	}
	f, err := root.OpenFile(filepath.Base(clean), flag, perm)
	if err != nil {
		closeQuietly(root)
		return nil, nil, err
	}
	return f, root, nil
}

func scanSkills(root string) []SkillInfo {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}
	var out []SkillInfo
	if walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(d.Name(), "SKILL.md") {
			raw, readErr := readFileScoped(path)
			if readErr != nil {
				return nil
			}
			name, desc := parseSkillFrontmatter(string(raw))
			if name == "" {
				name = filepath.Base(filepath.Dir(path))
			}
			out = append(out, SkillInfo{
				Name:        name,
				Description: desc,
				FilePath:    path,
			})
		}
		return nil
	}); walkErr != nil {
		_ = walkErr
	}
	return out
}

func parseSkillFrontmatter(content string) (name, desc string) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", ""
	}
	for i := 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "---" {
			break
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		switch key {
		case "name":
			name = val
		case "description":
			desc = val
		}
	}
	return name, desc
}

type mcpFile struct {
	MCPServers map[string]mcpServerEntry `json:"mcpServers"`
}

type mcpServerEntry struct {
	Command     string `json:"command"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Enabled     *bool  `json:"enabled"`
}

func loadMCPServers(path string) ([]MCPServerInfo, error) {
	raw, err := readFileScoped(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var parsed mcpFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]MCPServerInfo, 0, len(parsed.MCPServers))
	for name, entry := range parsed.MCPServers {
		enabled := true
		if entry.Enabled != nil {
			enabled = *entry.Enabled
		}
		transport := "stdio"
		if strings.TrimSpace(entry.URL) != "" {
			transport = "http"
		}
		out = append(out, MCPServerInfo{
			Name:           name,
			Description:    strings.TrimSpace(entry.Description),
			Transport:      transport,
			DefaultEnabled: enabled,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// SanitizeMCPServerName matches Pi's mcp__<server>__<tool> naming rule.
func SanitizeMCPServerName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// BuildRPCArgs constructs the `pi` CLI arguments for the chosen resources.
func BuildRPCArgs(cat Catalog, sel Selection, opts LaunchOptions) []string {
	args := []string{"--mode", "rpc"}
	if opts.NoSession {
		args = append(args, "--no-session")
	}
	if strings.TrimSpace(opts.Model) != "" {
		args = append(args, "--model", strings.TrimSpace(opts.Model))
	}

	// Disable auto-discovered extensions so only user-selected extensions load.
	args = append(args, "--no-extensions")
	if strings.TrimSpace(opts.ExtensionPath) != "" {
		args = append(args, "-e", opts.ExtensionPath)
	}
	for _, ext := range cat.Extensions {
		if !sel.Extensions[ext.Name] {
			continue
		}
		for _, p := range ext.Paths {
			if strings.TrimSpace(p) != "" {
				args = append(args, "-e", p)
			}
		}
	}

	// Count enabled MCP servers early so builtin:mcp is explicitly loaded when needed.
	enabledMCP := 0
	var excludedMCP []string
	for _, srv := range cat.MCPServers {
		if sel.MCPServers[srv.Name] {
			enabledMCP++
		} else {
			excludedMCP = append(excludedMCP, "mcp__"+SanitizeMCPServerName(srv.Name)+"__*")
		}
	}
	if enabledMCP > 0 {
		args = append(args, "-e", "builtin:mcp")
	}
	if sel.Tools["codemode"] {
		args = append(args, "-e", "builtin:codemode")
	}
	if sel.Tools["tool_search"] {
		args = append(args, "-e", "builtin:tool-search")
	}

	// Tools selection.
	selectedTools := make([]string, 0, len(sel.Tools)+2)
	for name, on := range sel.Tools {
		if on && strings.TrimSpace(name) != "" {
			selectedTools = append(selectedTools, name)
		}
	}
	if len(selectedTools) == 0 {
		args = append(args, "--no-builtin-tools")
	} else {
		if strings.TrimSpace(opts.ExtensionPath) != "" {
			selectedTools = append(selectedTools, "game_frame", "game_window")
		}
		sort.Strings(selectedTools)
		args = append(args, "--tools", strings.Join(selectedTools, ","))
	}

	// Skills selection: disable auto-discovery and pass only user-selected skills.
	args = append(args, "--no-skills")
	for _, sk := range cat.Skills {
		if sel.Skills[sk.Name] && strings.TrimSpace(sk.FilePath) != "" {
			args = append(args, "--skill", sk.FilePath)
		}
	}

	// MCP selection.
	if enabledMCP == 0 {
		args = append(args, "--no-mcp")
	} else if len(excludedMCP) > 0 {
		sort.Strings(excludedMCP)
		args = append(args, "--exclude-tools", strings.Join(excludedMCP, ","))
	}

	return args
}

func discoverExtensions(agentDir string) []ExtensionInfo {
	byName := make(map[string]ExtensionInfo)

	// 1. Direct extensions in <agentDir>/extensions/.
	extDir := filepath.Join(agentDir, "extensions")
	if entries, err := os.ReadDir(extDir); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			full := filepath.Join(extDir, name)
			if entry.IsDir() {
				if hasExtensionEntry(full) {
					byName[name] = ExtensionInfo{
						Name:           name,
						Source:         "agent",
						Paths:          []string{full},
						DefaultEnabled: true,
					}
				}
				continue
			}
			ext := strings.ToLower(filepath.Ext(name))
			if ext == ".ts" || ext == ".js" || ext == ".mjs" {
				base := strings.TrimSuffix(name, filepath.Ext(name))
				byName[base] = ExtensionInfo{
					Name:           base,
					Source:         "agent",
					Paths:          []string{full},
					DefaultEnabled: true,
				}
			}
		}
	}

	// 2. Installed packages and explicit extension paths in <agentDir>/settings.json.
	for _, ext := range discoverSettingsExtensions(agentDir) {
		byName[ext.Name] = ext
	}

	out := make([]ExtensionInfo, 0, len(byName))
	for _, ext := range byName {
		out = append(out, ext)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func hasExtensionEntry(dir string) bool {
	for _, cand := range []string{"index.ts", "index.js", "index.mjs"} {
		if info, err := os.Stat(filepath.Join(dir, cand)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

type settingsFile struct {
	Packages   []json.RawMessage `json:"packages"`
	Extensions []string          `json:"extensions"`
}

type packageManifest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Pi          struct {
		Extensions []string `json:"extensions"`
	} `json:"pi"`
}

func discoverSettingsExtensions(agentDir string) []ExtensionInfo {
	raw, err := readFileScoped(filepath.Join(agentDir, "settings.json"))
	if err != nil {
		return nil
	}
	var sf settingsFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return nil
	}

	var out []ExtensionInfo
	for _, item := range sf.Packages {
		src := extractPackageSource(item)
		if src == "" {
			continue
		}
		if ext, ok := resolvePackageExtension(agentDir, src); ok {
			out = append(out, ext)
		}
	}

	for _, p := range sf.Extensions {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "-") || strings.HasPrefix(p, "builtin:") {
			continue
		}
		resolved := p
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(agentDir, resolved)
		}
		if stat, err := os.Stat(resolved); err != nil {
			continue
		} else {
			_ = stat
		}
		base := strings.TrimSuffix(filepath.Base(resolved), filepath.Ext(resolved))
		out = append(out, ExtensionInfo{
			Name:           base,
			Source:         "settings",
			Paths:          []string{resolved},
			DefaultEnabled: true,
		})
	}
	return out
}

func extractPackageSource(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.Source)
	}
	return ""
}

func resolvePackageExtension(agentDir, src string) (ExtensionInfo, bool) {
	var dir, name string
	switch {
	case strings.HasPrefix(src, "npm:"):
		pkg := stripNpmVersion(strings.TrimPrefix(src, "npm:"))
		name = pkg
		dir = filepath.Join(agentDir, "npm", "node_modules", filepath.FromSlash(pkg))
	case strings.HasPrefix(src, "git:"):
		repo := strings.TrimPrefix(src, "git:")
		repo = strings.TrimPrefix(repo, "https://")
		repo = strings.TrimPrefix(repo, "http://")
		repo = strings.TrimSuffix(repo, ".git")
		name = filepath.Base(repo)
		dir = filepath.Join(agentDir, "git", filepath.FromSlash(repo))
	default:
		dir = src
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(agentDir, dir)
		}
		name = filepath.Base(dir)
	}

	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ExtensionInfo{}, false
	}

	desc := ""
	var paths []string
	if raw, err := readFileScoped(filepath.Join(dir, "package.json")); err == nil {
		var mf packageManifest
		if json.Unmarshal(raw, &mf) == nil {
			if mf.Name != "" {
				name = mf.Name
			}
			desc = strings.TrimSpace(mf.Description)
			for _, rel := range mf.Pi.Extensions {
				rel = strings.TrimSpace(rel)
				if rel == "" || strings.HasPrefix(rel, "!") {
					continue
				}
				full := filepath.Join(dir, filepath.FromSlash(rel))
				paths = append(paths, expandExtensionPath(full)...)
			}
		}
	}
	if len(paths) == 0 {
		extSub := filepath.Join(dir, "extensions")
		if subInfo, err := os.Stat(extSub); err == nil && subInfo.IsDir() {
			paths = expandExtensionPath(extSub)
		} else if hasExtensionEntry(dir) {
			paths = []string{dir}
		}
	}
	if len(paths) == 0 {
		return ExtensionInfo{}, false
	}
	return ExtensionInfo{
		Name:           name,
		Source:         "package",
		Description:    desc,
		Paths:          paths,
		DefaultEnabled: true,
	}, true
}

func expandExtensionPath(p string) []string {
	info, err := os.Stat(p)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		return []string{p}
	}
	if hasExtensionEntry(p) {
		return []string{p}
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(p, name)
		if entry.IsDir() {
			if hasExtensionEntry(full) {
				out = append(out, full)
			}
			continue
		}
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".d.ts") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.") {
			continue
		}
		ext := filepath.Ext(lower)
		if ext == ".ts" || ext == ".js" || ext == ".mjs" {
			out = append(out, full)
		}
	}
	sort.Strings(out)
	return out
}

func stripNpmVersion(spec string) string {
	if strings.HasPrefix(spec, "@") {
		if scope, rest, ok := strings.Cut(spec, "/"); ok {
			pkg, after, found := strings.Cut(rest, "@")
			_, _ = after, found
			return scope + "/" + pkg
		}
		return spec
	}
	pkg, after, found := strings.Cut(spec, "@")
	_, _ = after, found
	return pkg
}

// SessionSummary describes a persisted Pi session JSONL file.
type SessionSummary struct {
	ID        string
	Title     string
	FilePath  string
	CWD       string
	UpdatedAt time.Time
}

// DiscoverSessions lists persisted Pi sessions matching cwd (or all if cwd is empty), newest first.
func DiscoverSessions(agentDir, cwd string) []SessionSummary {
	if strings.TrimSpace(agentDir) == "" {
		return nil
	}
	root := filepath.Join(agentDir, "sessions")
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil
	}

	wantCWD := normalizeCWD(cwd)
	var out []SessionSummary
	if walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		sum, ok := readSessionSummary(path, fi.ModTime(), wantCWD)
		if ok {
			out = append(out, sum)
		}
		return nil
	}); walkErr != nil {
		_ = walkErr
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

func normalizeCWD(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
}

type sessionLine struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	CWD       string `json:"cwd"`
	Name      string `json:"name"`
	Message   *struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

func readSessionSummary(path string, modTime time.Time, wantCWD string) (SessionSummary, bool) {
	f, root, err := openFileScoped(path, os.O_RDONLY, 0)
	if err != nil {
		return SessionSummary{}, false
	}
	defer closeQuietly(root)
	defer closeQuietly(f)

	rd := bufio.NewReaderSize(f, 32*1024)
	var (
		sum       SessionSummary
		gotHeader bool
		named     string
		firstUser string
	)

	// Scan header + first user prompt early, and check all lines for appended session_info renames.
	for lineNum := 0; ; lineNum++ {
		raw, readErr := rd.ReadBytes('\n')
		if len(raw) > 0 {
			shouldParse := lineNum < 60 || bytes.Contains(raw, []byte(`"session_info"`))
			if shouldParse {
				var rec sessionLine
				if json.Unmarshal(raw, &rec) == nil {
					switch rec.Type {
					case "session":
						gotHeader = true
						sum.ID = rec.ID
						sum.CWD = rec.CWD
						if wantCWD != "" && normalizeCWD(rec.CWD) != wantCWD {
							return SessionSummary{}, false
						}
					case "session_info":
						if strings.TrimSpace(rec.Name) != "" {
							named = strings.TrimSpace(rec.Name)
						}
					case "message":
						if firstUser == "" && rec.Message != nil && rec.Message.Role == "user" {
							firstUser = extractSnippet(rec.Message.Content)
						}
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	if !gotHeader {
		return SessionSummary{}, false
	}

	sum.FilePath = path
	sum.UpdatedAt = modTime
	switch {
	case named != "":
		sum.Title = named
	case firstUser != "":
		sum.Title = firstUser
	case sum.ID != "":
		sum.Title = sum.ID
	default:
		sum.Title = filepath.Base(path)
	}
	return sum, true
}

func extractSnippet(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &blocks); err == nil {
			for _, b := range blocks {
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					text = b.Text
					break
				}
			}
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) > 56 {
		return string(runes[:53]) + "..."
	}
	return text
}

// RenameSessionFile appends a Pi session_info entry chained to the session's current leaf.
func RenameSessionFile(sessionPath, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("session name cannot be empty")
	}
	if stat, err := os.Stat(sessionPath); err != nil {
		return err
	} else {
		_ = stat
	}
	parentID := findLastEntryID(sessionPath)
	var idBytes [4]byte
	if n, err := cryptorand.Read(idBytes[:]); err != nil {
		return err
	} else {
		_ = n
	}
	entry := struct {
		Type      string  `json:"type"`
		ID        string  `json:"id"`
		ParentID  *string `json:"parentId"`
		Timestamp string  `json:"timestamp"`
		Name      string  `json:"name"`
	}{
		Type:      "session_info",
		ID:        hex.EncodeToString(idBytes[:]),
		ParentID:  parentID,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Name:      name,
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	f, root, err := openFileScoped(sessionPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer closeQuietly(root)
	defer closeQuietly(f)
	written, err := f.Write(raw)
	_ = written
	return err
}

func findLastEntryID(sessionPath string) *string {
	f, root, err := openFileScoped(sessionPath, os.O_RDONLY, 0)
	if err != nil {
		return nil
	}
	defer closeQuietly(root)
	defer closeQuietly(f)

	rd := bufio.NewReaderSize(f, 32*1024)
	var lastID string
	for {
		raw, readErr := rd.ReadBytes('\n')
		if len(raw) > 0 {
			var header struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			}
			if json.Unmarshal(raw, &header) == nil && header.Type != "session" && header.ID != "" {
				lastID = header.ID
			}
		}
		if readErr != nil {
			break
		}
	}
	if lastID == "" {
		return nil
	}
	return &lastID
}
