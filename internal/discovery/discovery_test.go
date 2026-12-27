package discovery

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDiscoverFindsSkillsAndMCPServers(t *testing.T) {
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "agent")
	extraSkills := filepath.Join(tmp, "project-skills")

	// Agent skill with frontmatter.
	skillADir := filepath.Join(agentDir, "skills", "boss-guide")
	if err := os.MkdirAll(skillADir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillADir, "SKILL.md"), []byte(`---
name: boss-guide
description: Helps with tough boss mechanics
---
# Boss Guide
`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Extra skill without frontmatter name (falls back to dir name).
	skillBDir := filepath.Join(extraSkills, "gaming-companion")
	if err := os.MkdirAll(skillBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillBDir, "SKILL.md"), []byte("# Gaming Companion\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// mcp.json with two servers, one enabled and one disabled.
	mcpJSON := `{
  "mcpServers": {
    "wiki-search": {
      "url": "https://wiki.example.com/mcp",
      "description": "Search game wikis"
    },
    "local-notes": {
      "command": "npx",
      "args": ["-y", "notes-mcp"],
      "enabled": false
    }
  }
}`
	if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), []byte(mcpJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// Agent extensions dir with a JS extension and a non-extension JSON file.
	extDir := filepath.Join(agentDir, "extensions")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "pi-secrets.js"), []byte("export default function() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "guardrails.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Installed npm package in settings.json with pi.extensions entry.
	pkgDir := filepath.Join(agentDir, "npm", "node_modules", "pi-lens")
	if err := os.MkdirAll(filepath.Join(pkgDir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "dist", "index.js"), []byte("export default function() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{"name":"pi-lens","pi":{"extensions":["./dist/index.js"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Package whose pi.extensions points to a directory with a named .ts file (no index.ts).
	pkgDir2 := filepath.Join(agentDir, "npm", "node_modules", "@upstash", "context7-pi")
	if err := os.MkdirAll(filepath.Join(pkgDir2, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir2, "extensions", "context7.ts"), []byte("export default function() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir2, "package.json"), []byte(`{"name":"@upstash/context7-pi","pi":{"extensions":["./extensions"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(`{"packages":["npm:pi-lens",{"source":"npm:@upstash/context7-pi"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cat, err := Discover(agentDir, extraSkills)
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}

	if len(cat.Tools) == 0 {
		t.Fatal("expected built-in tools to be populated")
	}

	if len(cat.Extensions) != 3 {
		t.Fatalf("got %d extensions, want 3: %+v", len(cat.Extensions), cat.Extensions)
	}
	if cat.Extensions[0].Name != "@upstash/context7-pi" || len(cat.Extensions[0].Paths) != 1 || filepath.Base(cat.Extensions[0].Paths[0]) != "context7.ts" {
		t.Fatalf("expected directory extension to expand to context7.ts, got: %+v", cat.Extensions[0])
	}
	if cat.Extensions[1].Name != "pi-lens" || cat.Extensions[1].Source != "package" || len(cat.Extensions[1].Paths) != 1 {
		t.Fatalf("unexpected ext[1]: %+v", cat.Extensions[1])
	}
	if cat.Extensions[2].Name != "pi-secrets" || cat.Extensions[2].Source != "agent" {
		t.Fatalf("unexpected ext[2]: %+v", cat.Extensions[2])
	}

	if len(cat.Skills) != 2 {
		t.Fatalf("got %d skills, want 2: %+v", len(cat.Skills), cat.Skills)
	}
	if cat.Skills[0].Name != "boss-guide" || cat.Skills[0].Description != "Helps with tough boss mechanics" {
		t.Fatalf("unexpected skill[0]: %+v", cat.Skills[0])
	}
	if cat.Skills[1].Name != "gaming-companion" {
		t.Fatalf("unexpected skill[1]: %+v", cat.Skills[1])
	}

	if len(cat.MCPServers) != 2 {
		t.Fatalf("got %d MCP servers, want 2: %+v", len(cat.MCPServers), cat.MCPServers)
	}
	if cat.MCPServers[0].Name != "local-notes" || cat.MCPServers[0].DefaultEnabled {
		t.Fatalf("unexpected mcp[0]: %+v", cat.MCPServers[0])
	}
	if cat.MCPServers[1].Name != "wiki-search" || !cat.MCPServers[1].DefaultEnabled || cat.MCPServers[1].Description != "Search game wikis" {
		t.Fatalf("unexpected mcp[1]: %+v", cat.MCPServers[1])
	}
}

func TestDiscoverHandlesMissingDirs(t *testing.T) {
	cat, err := Discover(filepath.Join(t.TempDir(), "does-not-exist"))
	if err != nil {
		t.Fatalf("expected nil error for missing dir, got %v", err)
	}
	if len(cat.Tools) == 0 {
		t.Fatal("expected built-in tools even when agentDir is missing")
	}
	if len(cat.Skills) != 0 || len(cat.MCPServers) != 0 {
		t.Fatalf("expected empty skills/mcp, got %d/%d", len(cat.Skills), len(cat.MCPServers))
	}
}

func TestBuildRPCArgsSelection(t *testing.T) {
	cat := Catalog{
		Tools: DefaultTools(),
		Extensions: []ExtensionInfo{
			{Name: "pi-lens", Source: "package", Paths: []string{`C:\pkg\pi-lens\dist\index.js`}},
			{Name: "pi-secrets", Source: "agent", Paths: []string{`C:\agent\extensions\pi-secrets.js`}},
		},
		Skills: []SkillInfo{
			{Name: "boss-guide", FilePath: `C:\skills\boss-guide\SKILL.md`},
			{Name: "gaming-companion", FilePath: `D:\repo\skills\gaming-companion\SKILL.md`},
		},
		MCPServers: []MCPServerInfo{
			{Name: "wiki-search", DefaultEnabled: true},
			{Name: "local-notes", DefaultEnabled: true},
		},
	}

	t.Run("selected tools, one extension, one skill, one mcp server, sidekick extension", func(t *testing.T) {
		sel := Selection{
			Tools:      map[string]bool{"read": true, "grep": true, "codemode": true},
			Extensions: map[string]bool{"pi-secrets": true},
			Skills:     map[string]bool{"gaming-companion": true},
			MCPServers: map[string]bool{"wiki-search": true},
		}
		got := BuildRPCArgs(cat, sel, LaunchOptions{
			ExtensionPath: `D:\repo\extensions\index.ts`,
			NoSession:     true,
		})
		want := []string{
			"--mode", "rpc",
			"--no-session",
			"--no-extensions",
			"-e", `D:\repo\extensions\index.ts`,
			"-e", `C:\agent\extensions\pi-secrets.js`,
			"-e", "builtin:mcp",
			"-e", "builtin:codemode",
			"--tools", "codemode,game_frame,game_window,grep,read",
			"--no-skills",
			"--skill", `D:\repo\skills\gaming-companion\SKILL.md`,
			"--exclude-tools", "mcp__local_notes__*",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("args mismatch\ngot:  %#v\nwant: %#v", got, want)
		}
	})

	t.Run("no tools, no extra extensions, and no mcp disables builtins and mcp", func(t *testing.T) {
		sel := Selection{
			Tools:      map[string]bool{},
			Extensions: map[string]bool{},
			Skills:     map[string]bool{},
			MCPServers: map[string]bool{},
		}
		got := BuildRPCArgs(cat, sel, LaunchOptions{
			ExtensionPath: `D:\repo\extensions\index.ts`,
		})
		want := []string{
			"--mode", "rpc",
			"--no-extensions",
			"-e", `D:\repo\extensions\index.ts`,
			"--no-builtin-tools",
			"--no-skills",
			"--no-mcp",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("args mismatch\ngot:  %#v\nwant: %#v", got, want)
		}
	})
}

func TestDiscoverSessionsFiltersByCWDAndSortsNewestFirst(t *testing.T) {
	agentDir := t.TempDir()
	cwd := `D:\Project\pi-gamer-sidekick`
	sessDir := filepath.Join(agentDir, "sessions", "--D--Project-pi-gamer-sidekick--")
	otherDir := filepath.Join(agentDir, "sessions", "--C--Other--")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	older := filepath.Join(sessDir, "2026-12-26T10-00-00Z_aaa.jsonl")
	if err := os.WriteFile(older, []byte(
		`{"type":"session","version":3,"id":"aaa","timestamp":"2026-12-26T10:00:00Z","cwd":"D:\\Project\\pi-gamer-sidekick"}`+"\n"+
			`{"type":"message","id":"msg-leaf-1","parentId":null,"message":{"role":"user","content":"What build is best for Malenia?"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	_ = os.Chtimes(older, oldTime, oldTime)

	newer := filepath.Join(sessDir, "2026-12-27T12-00-00Z_bbb.jsonl")
	if err := os.WriteFile(newer, []byte(
		`{"type":"session","version":3,"id":"bbb","timestamp":"2026-12-27T12:00:00Z","cwd":"D:/Project/pi-gamer-sidekick"}`+"\n"+
			`{"type":"session_info","name":"Elden Ring Run"}`+"\n"+
			`{"type":"message","message":{"role":"user","content":[{"type":"text","text":"Check my flasks"}]}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	newTime := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	_ = os.Chtimes(newer, newTime, newTime)

	other := filepath.Join(otherDir, "2026-12-27T15-00-00Z_ccc.jsonl")
	if err := os.WriteFile(other, []byte(
		`{"type":"session","version":3,"id":"ccc","timestamp":"2026-12-27T15:00:00Z","cwd":"C:\\Other"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}

	got := DiscoverSessions(agentDir, cwd)
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(got), got)
	}
	if got[0].ID != "bbb" || got[0].Title != "Elden Ring Run" {
		t.Fatalf("unexpected newest session: %+v", got[0])
	}
	if got[1].ID != "aaa" || got[1].Title != "What build is best for Malenia?" {
		t.Fatalf("unexpected older session: %+v", got[1])
	}

	if err := RenameSessionFile(older, "Malenia Build"); err != nil {
		t.Fatalf("RenameSessionFile failed: %v", err)
	}
	rawRenamed, err := os.ReadFile(older)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawRenamed), `"parentId":"msg-leaf-1"`) {
		t.Fatalf("expected session_info to chain parentId to previous leaf msg-leaf-1, got:\n%s", string(rawRenamed))
	}
	after := DiscoverSessions(agentDir, cwd)
	found := false
	for _, s := range after {
		if s.ID == "aaa" {
			found = true
			if s.Title != "Malenia Build" {
				t.Fatalf("expected renamed title %q, got %q", "Malenia Build", s.Title)
			}
		}
	}
	if !found {
		t.Fatal("renamed session not found after DiscoverSessions")
	}
}
