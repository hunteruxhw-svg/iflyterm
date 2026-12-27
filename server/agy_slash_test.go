package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSkillFrontmatterSingleAndMultiline(t *testing.T) {
	raw1 := "---\nname: rbuild\ndescription: Remote arm64 build runner\n---\n# body\n"
	fm1 := parseSkillFrontmatter(raw1)
	if fm1.name != "rbuild" || fm1.description != "Remote arm64 build runner" || fm1.slashDisabled {
		t.Fatalf("unexpected fm1: %+v", fm1)
	}

	raw2 := "\xef\xbb\xbf---\r\nname: conversations\r\ndescription: >-\r\n  Manage local conversations\r\n  programmatically over HTTP.\r\ndisable-slash-command: true\r\n---\r\n"
	fm2 := parseSkillFrontmatter(raw2)
	if fm2.name != "conversations" || !fm2.slashDisabled {
		t.Fatalf("expected conversations with slashDisabled=true, got %+v", fm2)
	}
	if !strings.Contains(fm2.description, "Manage local conversations programmatically over HTTP.") {
		t.Fatalf("unexpected multiline description: %q", fm2.description)
	}

	raw3 := "---\nname: internal-helper\nuser-invocable: false\n---\n"
	fm3 := parseSkillFrontmatter(raw3)
	if !fm3.slashDisabled {
		t.Fatalf("expected user-invocable:false to set slashDisabled=true")
	}
}

func TestBuildSlashCatalogDiscoversSkillsAndDeduplicates(t *testing.T) {
	tmp := t.TempDir()
	agyRoot := filepath.Join(tmp, "agy-data")
	wsRoot := filepath.Join(tmp, "workspace")
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", agyRoot)

	writeFile := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace skill (should take precedence over builtin with same name).
	writeFile(filepath.Join(wsRoot, ".agents", "skills", "demo-skill", "SKILL.md"),
		"---\nname: demo-skill\ndescription: Workspace demo skill\n---\n")
	// Workspace claude command (.md file).
	writeFile(filepath.Join(wsRoot, ".claude", "commands", "deploy-check.md"),
		"---\ndescription: Run pre-deploy verification\n---\n")
	// Builtin enabled skill + duplicate name + disabled skill.
	writeFile(filepath.Join(agyRoot, "builtin", "skills", "demo-skill", "SKILL.md"),
		"---\nname: demo-skill\ndescription: Duplicate builtin skill\n---\n")
	writeFile(filepath.Join(agyRoot, "builtin", "skills", "run-workflow", "SKILL.md"),
		"---\nname: run-workflow\ndescription: >-\n  Run a dynamic Python workflow.\n---\n")
	writeFile(filepath.Join(agyRoot, "builtin", "skills", "swarm_monitor", "SKILL.md"),
		"---\nname: swarm_monitor\ndescription: Internal monitor\ndisable-slash-command: true\n---\n")

	store := newSlashCatalogStore()
	items := store.list("agy", wsRoot, true)

	byName := map[string]SlashCommandItem{}
	for _, it := range items {
		if _, dup := byName[strings.ToLower(it.Name)]; dup {
			t.Fatalf("duplicate slash command returned: %s", it.Name)
		}
		byName[strings.ToLower(it.Name)] = it
	}

	if _, ok := byName["btw"]; !ok {
		t.Fatalf("expected builtin /btw in agy catalog")
	}
	if resume, ok := byName["resume"]; !ok || !resume.InteractiveTUI {
		t.Fatalf("expected interactive builtin /resume in agy catalog, got %+v", resume)
	}
	if cfg, ok := byName["config"]; !ok || !cfg.InteractiveTUI {
		t.Fatalf("expected interactive builtin /config in agy catalog, got %+v", cfg)
	}
	if _, ok := byName["rename"]; !ok {
		t.Fatalf("expected app-native /rename in agy catalog")
	}
	if demo, ok := byName["demo-skill"]; !ok || demo.Source != "workspace" || demo.Description != "Workspace demo skill" {
		t.Fatalf("expected workspace demo-skill to win deduplication, got %+v", demo)
	}
	if cmd, ok := byName["deploy-check"]; !ok || cmd.Category != "command" || cmd.Command != "/deploy-check" {
		t.Fatalf("expected workspace command /deploy-check, got %+v", cmd)
	}
	if wf, ok := byName["run-workflow"]; !ok || wf.Source != "builtin" || !strings.Contains(wf.Description, "Python workflow") {
		t.Fatalf("expected builtin skill /run-workflow, got %+v", wf)
	}
	if _, ok := byName["swarm_monitor"]; ok {
		t.Fatalf("expected disabled skill swarm_monitor to be filtered out")
	}
}

func TestMCPSubcommandsAndDynamicServerArgs(t *testing.T) {
	tmp := t.TempDir()
	agyRoot := filepath.Join(tmp, "agy-data")
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", agyRoot)

	for _, srv := range []string{"alpha-mcp", "beta-debug"} {
		if err := os.MkdirAll(filepath.Join(agyRoot, "mcp", srv), 0755); err != nil {
			t.Fatal(err)
		}
	}

	store := newSlashCatalogStore()
	items := store.list("agy", "", true)

	var mcpItem *SlashCommandItem
	for i := range items {
		if items[i].Name == "mcp" {
			mcpItem = &items[i]
			break
		}
	}
	if mcpItem == nil {
		t.Fatalf("expected /mcp in agy builtin commands")
	}
	var restartArg, disableArg *SlashArgOption
	for i := range mcpItem.Args {
		switch mcpItem.Args[i].Value {
		case "restart":
			restartArg = &mcpItem.Args[i]
		case "disable":
			disableArg = &mcpItem.Args[i]
		}
	}
	if restartArg == nil || disableArg == nil {
		t.Fatalf("expected restart and disable subcommands under /mcp, got %+v", mcpItem.Args)
	}
	if len(restartArg.NextArgs) != 2 || restartArg.NextArgs[0].Value != "alpha-mcp" || restartArg.NextArgs[1].Value != "beta-debug" {
		t.Fatalf("expected dynamic MCP server names in restart next_args, got %+v", restartArg.NextArgs)
	}

	// Verify deep copy isolation: mutating returned Args/NextArgs must not pollute cached copy or sibling subcommands.
	restartArg.NextArgs[0].Value = "mutated"
	if disableArg.NextArgs[0].Value != "alpha-mcp" {
		t.Fatalf("expected sibling subcommand NextArgs to be isolated, got %q", disableArg.NextArgs[0].Value)
	}
	cached := store.list("agy", "", false)
	for i := range cached {
		if cached[i].Name == "mcp" {
			for _, a := range cached[i].Args {
				if a.Value == "restart" && a.NextArgs[0].Value != "alpha-mcp" {
					t.Fatalf("expected cached NextArgs to be isolated from caller mutation, got %q", a.NextArgs[0].Value)
				}
			}
		}
	}
}

func TestNormalizeSafeLocalDirRejectsUnsafeInputs(t *testing.T) {
	tmp := t.TempDir()
	if got := normalizeSafeLocalDir(tmp); got == "" {
		t.Fatalf("expected valid temp dir to be accepted")
	}
	for _, bad := range []string{
		"",
		"relative/path",
		`\\server\share`,
		"//server/share",
		tmp + "\n",
		tmp + "\x00",
		tmp + "\x1b",
	} {
		if got := normalizeSafeLocalDir(bad); got != "" {
			t.Fatalf("expected unsafe path %q to be rejected, got %q", bad, got)
		}
	}
}
