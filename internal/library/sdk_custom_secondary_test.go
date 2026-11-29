package library

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func sdkCustomLibraryProfileInstall(t *testing.T, worker, home, base string, library *sdk.AgentLibrary) sdk.AgentDescriptor {
	t.Helper()
	descriptor := sdk.AgentDescriptor{
		ID:          base + "-sdk-custom",
		Name:        "SDK custom " + base,
		Profile:     &sdk.AgentProfile{Target: base},
		ConfigFiles: []string{".sdk-custom-" + base + ".json"},
		Library:     library,
	}
	write(t, filepath.Join(home, descriptor.ConfigFiles[0]), `{"personal":"kept"}`)
	source := t.TempDir()
	entry := filepath.Base(worker)
	body, err := os.ReadFile(worker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, entry), body, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := sdk.Manifest{
		Schema:  1,
		ID:      "fixture-custom-" + base,
		Version: "1.0.0",
		Runtime: "exec",
		Entry:   entry,
		Contract: sdk.Contract{
			Version:      sdk.APIVersion{Major: 1, Minor: 5},
			Capabilities: []sdk.Capability{sdk.AgentWiring},
		},
		Agents: []sdk.AgentDescriptor{descriptor},
	}
	body, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(source, sdk.ManifestFile), string(body))
	host := extension.Default()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := host.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := host.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func hasProblem(res *Result, agentID, what string) bool {
	return res != nil && slices.ContainsFunc(res.Problems, func(p Problem) bool {
		return p.Agent == agentID && p.What == what
	})
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to remain absent, got err=%v", path, err)
	}
}

func TestSDKCustomLibraryRefusesBaseSecondaryWrites(t *testing.T) {
	worker := sdkProfileLibraryWorker(t)

	t.Run("claude", func(t *testing.T) {
		home := sandbox(t)
		baseSettings := filepath.Join(home, ".claude", "settings.json")
		before := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"base-claude-hook"}]}]},"env":{"KEEP":"1"}}`
		write(t, baseSettings, before)
		descriptor := sdkCustomLibraryProfileInstall(t, worker, home, "claude", &sdk.AgentLibrary{
			Skills:    ".sdk-claude/skills",
			MCP:       ".sdk-claude/mcp.json",
			MCPFormat: "claude",
		})
		sdkProfileLibraryAdopt(t, descriptor)

		view, err := Read(nil)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(view.HookAgents, func(row HookAgentView) bool { return row.ID == "claude" }); i < 0 {
			t.Fatal("missing claude in HookAgents")
		} else if row := view.HookAgents[i]; row.File != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected claude HookAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.EnvAgents, func(row EnvAgentView) bool { return row.ID == "claude" }); i < 0 {
			t.Fatal("missing claude in EnvAgents")
		} else if row := view.EnvAgents[i]; row.File != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected claude EnvAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.RuleAgents, func(row RuleAgentView) bool { return row.ID == "claude" }); i < 0 {
			t.Fatal("missing claude in RuleAgents")
		} else if row := view.RuleAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected claude RuleAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.CommandAgents, func(row CommandAgentView) bool { return row.ID == "claude" }); i < 0 {
			t.Fatal("missing claude in CommandAgents")
		} else if row := view.CommandAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected claude CommandAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.SubagentAgents, func(row SubagentAgentView) bool { return row.ID == "claude" }); i < 0 {
			t.Fatal("missing claude in SubagentAgents")
		} else if row := view.SubagentAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected claude SubagentAgentView: %+v", row)
		}
		if f := foundBy(view.FoundHooks, "claude", "base-claude-hook"); f != nil {
			t.Fatalf("custom SDK claude read base hooks: %+v", f)
		}

		if res, err := SaveHook("", Hook{Name: "h1", Event: "turn-end", Command: "check-cmd", Agents: []string{"claude"}}); err != nil || !hasProblem(res, "claude", "hook:h1") {
			t.Fatalf("SaveHook should refuse custom SDK claude base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveEnv("", EnvVar{Name: "MY_VAR", Value: "one", Agents: []string{"claude"}}); err != nil || !hasProblem(res, "claude", "env:MY_VAR") {
			t.Fatalf("SaveEnv should refuse custom SDK claude base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveRule("", Rule{Name: "r1", Body: "keep it short", Agents: []string{"claude"}}); err != nil || !hasProblem(res, "claude", "rule:r1") {
			t.Fatalf("SaveRule should refuse custom SDK claude base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveCommand("", Command{Name: "c1", Description: "desc", Prompt: "run check", Agents: []string{"claude"}}); err != nil || !hasProblem(res, "claude", "command:c1") {
			t.Fatalf("SaveCommand should refuse custom SDK claude base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveSubagent("", Subagent{Name: "s1", Description: "helper", Prompt: "be helpful", Agents: []string{"claude"}}); err != nil || !hasProblem(res, "claude", "subagent:s1") {
			t.Fatalf("SaveSubagent should refuse custom SDK claude base write: err=%v res=%+v", err, res)
		}

		if got := read(t, baseSettings); got != before {
			t.Fatalf("custom SDK claude modified base settings.json: %q", got)
		}
		assertAbsent(t, filepath.Join(home, ".claude", "rules"))
		assertAbsent(t, filepath.Join(home, ".claude", "commands"))
		assertAbsent(t, filepath.Join(home, ".claude", "agents"))
	})

	t.Run("codex", func(t *testing.T) {
		home := sandbox(t)
		baseConfig := filepath.Join(home, ".codex", "config.toml")
		baseHooks := filepath.Join(home, ".codex", "hooks.json")
		beforeConfig := "model = \"base\"\n"
		beforeHooks := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"base-codex-hook"}]}]}}`
		write(t, baseConfig, beforeConfig)
		write(t, baseHooks, beforeHooks)
		descriptor := sdkCustomLibraryProfileInstall(t, worker, home, "codex", &sdk.AgentLibrary{
			Skills:    ".sdk-codex/skills",
			MCP:       ".sdk-codex/config.toml",
			MCPFormat: "codex",
		})
		sdkProfileLibraryAdopt(t, descriptor)

		view, err := Read(nil)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(view.HookAgents, func(row HookAgentView) bool { return row.ID == "codex" }); i < 0 {
			t.Fatal("missing codex in HookAgents")
		} else if row := view.HookAgents[i]; row.File != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected codex HookAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.EnvAgents, func(row EnvAgentView) bool { return row.ID == "codex" }); i < 0 {
			t.Fatal("missing codex in EnvAgents")
		} else if row := view.EnvAgents[i]; row.File != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected codex EnvAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.SubagentAgents, func(row SubagentAgentView) bool { return row.ID == "codex" }); i < 0 {
			t.Fatal("missing codex in SubagentAgents")
		} else if row := view.SubagentAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected codex SubagentAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.CommandAgents, func(row CommandAgentView) bool { return row.ID == "codex" }); i < 0 {
			t.Fatal("missing codex in CommandAgents")
		} else if row := view.CommandAgents[i]; row.Dir != "" || row.No != codexNoCommands {
			t.Errorf("unexpected codex CommandAgentView: %+v", row)
		}
		if f := foundBy(view.FoundHooks, "codex", "base-codex-hook"); f != nil {
			t.Fatalf("custom SDK codex read base hooks: %+v", f)
		}

		if res, err := SaveHook("", Hook{Name: "h1", Event: "turn-end", Command: "check-cmd", Agents: []string{"codex"}}); err != nil || !hasProblem(res, "codex", "hook:h1") {
			t.Fatalf("SaveHook should refuse custom SDK codex base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveEnv("", EnvVar{Name: "MY_VAR", Value: "one", Agents: []string{"codex"}}); err != nil || !hasProblem(res, "codex", "env:MY_VAR") {
			t.Fatalf("SaveEnv should refuse custom SDK codex base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveSubagent("", Subagent{Name: "s1", Description: "helper", Prompt: "be helpful", Agents: []string{"codex"}}); err != nil || !hasProblem(res, "codex", "subagent:s1") {
			t.Fatalf("SaveSubagent should refuse custom SDK codex base write: err=%v res=%+v", err, res)
		}

		if got := read(t, baseConfig); got != beforeConfig {
			t.Fatalf("custom SDK codex modified base config.toml: %q", got)
		}
		if got := read(t, baseHooks); got != beforeHooks {
			t.Fatalf("custom SDK codex modified base hooks.json: %q", got)
		}
		assertAbsent(t, filepath.Join(home, ".codex", "agents"))
	})

	t.Run("opencode", func(t *testing.T) {
		home := sandbox(t)
		descriptor := sdkCustomLibraryProfileInstall(t, worker, home, "opencode", &sdk.AgentLibrary{
			Skills:    ".sdk-oc/skills",
			MCP:       ".sdk-oc/opencode.json",
			MCPFormat: "opencode",
		})
		sdkProfileLibraryAdopt(t, descriptor)

		view, err := Read(nil)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(view.CommandAgents, func(row CommandAgentView) bool { return row.ID == "opencode" }); i < 0 {
			t.Fatal("missing opencode in CommandAgents")
		} else if row := view.CommandAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected opencode CommandAgentView: %+v", row)
		}
		if i := slices.IndexFunc(view.SubagentAgents, func(row SubagentAgentView) bool { return row.ID == "opencode" }); i < 0 {
			t.Fatal("missing opencode in SubagentAgents")
		} else if row := view.SubagentAgents[i]; row.Dir != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected opencode SubagentAgentView: %+v", row)
		}

		if res, err := SaveCommand("", Command{Name: "c1", Description: "desc", Prompt: "run check", Agents: []string{"opencode"}}); err != nil || !hasProblem(res, "opencode", "command:c1") {
			t.Fatalf("SaveCommand should refuse custom SDK opencode base write: err=%v res=%+v", err, res)
		}
		if res, err := SaveSubagent("", Subagent{Name: "s1", Description: "helper", Prompt: "be helpful", Agents: []string{"opencode"}}); err != nil || !hasProblem(res, "opencode", "subagent:s1") {
			t.Fatalf("SaveSubagent should refuse custom SDK opencode base write: err=%v res=%+v", err, res)
		}

		assertAbsent(t, filepath.Join(home, ".config", "opencode", "commands"))
		assertAbsent(t, filepath.Join(home, ".config", "opencode", "agents"))
	})

	t.Run("dsh", func(t *testing.T) {
		home := sandbox(t)
		wasTool, wasRun := dshTool, dshPluginRun
		dshTool = func(*agent.Agent) (string, string) {
			t.Fatal("unexpected dshTool call for custom SDK dsh")
			return "", ""
		}
		dshPluginRun = func(bin, dir, cwd string, args ...string) (string, error) {
			t.Fatalf("unexpected dshPluginRun call for custom SDK dsh: %v", args)
			return "", nil
		}
		t.Cleanup(func() {
			dshTool, dshPluginRun = wasTool, wasRun
			dshInstallMu.Lock()
			clear(dshInstallFailed)
			dshInstallMu.Unlock()
		})
		basePatch := filepath.Join(home, ".dsh", "profiles", "web", "cordis.patch.yml")
		beforePatch := "- id: keep-plugin\n  disabled: false\n"
		write(t, basePatch, beforePatch)
		descriptor := sdkCustomLibraryProfileInstall(t, worker, home, "dsh", &sdk.AgentLibrary{
			MCP:       ".sdk-dsh/cordis.patch.yml",
			MCPFormat: "claude",
		})
		sdkProfileLibraryAdopt(t, descriptor)

		view, err := Read(nil)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(view.HookAgents, func(row HookAgentView) bool { return row.ID == "dsh" }); i < 0 {
			t.Fatal("missing dsh in HookAgents")
		} else if row := view.HookAgents[i]; row.File != "" || !strings.Contains(row.No, "custom SDK Library paths") {
			t.Errorf("unexpected dsh HookAgentView: %+v", row)
		}

		if res, err := SaveHook("", Hook{Name: "dsh-h1", Event: "turn-end", Command: "check-cmd", Agents: []string{"dsh"}}); err != nil || !hasProblem(res, "dsh", "hook:dsh-h1") {
			t.Fatalf("SaveHook should refuse custom SDK dsh base write: err=%v res=%+v", err, res)
		}
		assertAbsent(t, filepath.Join(home, ".dsh", "magpie-hooks.json"))
		if got := read(t, basePatch); got != beforePatch {
			t.Fatalf("custom SDK dsh modified base cordis.patch.yml: %q", got)
		}
		if sp, why := hookSpecFor(&Target{
			Agent:     &agent.Agent{ID: "dsh", Name: "DeepSeek Harness", Dir: filepath.Join(home, ".dsh")},
			MCP:       &mcpFile{Path: filepath.Join(home, ".sdk-dsh", "cordis.patch.yml"), Format: fmtDsh},
			customSDK: true,
		}); sp != nil || !strings.Contains(why, "custom SDK Library paths") {
			t.Fatalf("hookSpecFor allowed customSDK dsh target: sp=%+v why=%q", sp, why)
		}
		if sp, why := dshHookSpec(&Target{
			Agent: &agent.Agent{ID: "dsh", Name: "DeepSeek Harness", Dir: filepath.Join(home, ".dsh")},
			MCP:   &mcpFile{Path: filepath.Join(home, ".sdk-dsh", "cordis.patch.yml"), Format: fmtClaude},
		}); sp != nil || why == "" {
			t.Fatalf("dshHookSpec allowed non-dsh MCP format: sp=%+v why=%q", sp, why)
		}
	})
}

func TestSDKCustomLibraryPreservesProfileRelativeRoutes(t *testing.T) {
	worker := sdkProfileLibraryWorker(t)

	t.Run("grok-app-selected-file", func(t *testing.T) {
		home, baseHookFile := sdkGrokHookHome(t)
		customHookFile := filepath.Join(home, sdkGrokCustomFile)
		write(t, customHookFile, "model = \"custom\"\n")
		descriptor := sdkGrokHookFixture(t, worker, home, sdk.AgentLibrary{
			MCP:       sdkGrokCustomFile,
			MCPFormat: "grok",
		})
		sdkProfileLibraryAdopt(t, descriptor)

		ok(t)(SaveHook("", Hook{Name: "custom-stop", Event: "turn-end", Command: "custom-cmd", Agents: []string{"grok-app"}}))
		got := read(t, customHookFile)
		if !strings.Contains(got, "custom-cmd") || !strings.Contains(got, `model = "custom"`) {
			t.Fatalf("custom grok-app hook did not land in selected file: %q", got)
		}
		if got := read(t, baseHookFile); got != sdkGrokBaseHook {
			t.Fatalf("custom grok-app hook modified base file: %q", got)
		}

		ok(t)(RemoveHooks([]string{"custom-stop"}))
		if got := strings.TrimSpace(read(t, customHookFile)); got != `model = "custom"` {
			t.Fatalf("removing custom grok-app hook did not restore selected file: %q", got)
		}
		if got := read(t, baseHookFile); got != sdkGrokBaseHook {
			t.Fatalf("removing custom grok-app hook modified base file: %q", got)
		}
	})

	t.Run("kiro-cli-rules", func(t *testing.T) {
		home := sandbox(t)
		customDir := filepath.Join(home, ".sdk-kiro", "steering")
		customInstr := filepath.Join(customDir, "AGENTS.md")
		withInstr := &Target{
			Agent:        &agent.Agent{ID: "kiro-cli", Name: "Kiro CLI"},
			Instructions: customInstr,
			customSDK:    true,
		}
		sp, why := ruleSpecOf(withInstr)
		if sp == nil || why != "" || sp.dir != customDir {
			t.Fatalf("custom kiro-cli with Instructions did not stay profile-relative: sp=%+v why=%q", sp, why)
		}
		l := &Library{
			Rules:   []*Rule{{Name: "style", Body: "keep it short", Agents: []string{"kiro-cli"}}},
			Applied: map[string]*Applied{},
		}
		res := &Result{}
		l.syncRules(withInstr, newBackups(), res)
		if len(res.Problems) != 0 {
			t.Fatalf("profile-relative kiro-cli rule sync failed: %+v", res.Problems)
		}
		if got := strings.TrimSpace(read(t, filepath.Join(customDir, "style.md"))); got != "keep it short" {
			t.Fatalf("profile-relative kiro-cli rule missing: %q", got)
		}
		assertAbsent(t, filepath.Join(home, ".kiro", "steering"))

		withoutInstr := &Target{
			Agent:     &agent.Agent{ID: "kiro-cli", Name: "Kiro CLI"},
			customSDK: true,
		}
		sp, why = ruleSpecOf(withoutInstr)
		if sp != nil || !strings.Contains(why, "custom SDK Library paths") {
			t.Fatalf("custom kiro-cli without Instructions fell back to base steering: sp=%+v why=%q", sp, why)
		}
		res = &Result{}
		l.syncRules(withoutInstr, newBackups(), res)
		if !hasProblem(res, "kiro-cli", "rule:style") {
			t.Fatalf("custom kiro-cli without Instructions did not record refusal: %+v", res.Problems)
		}
		assertAbsent(t, filepath.Join(home, ".kiro", "steering"))
	})
}

func TestSDKProfileWithoutLibraryOverridePreservesBaseSecondaryBehavior(t *testing.T) {
	worker := sdkProfileLibraryWorker(t)
	home := sandbox(t)
	descriptor := sdkCustomLibraryProfileInstall(t, worker, home, "claude", nil)
	target := sdkProfileLibraryAdopt(t, descriptor)
	if target.customSDK {
		t.Fatal("SDK profile without Library override should not set customSDK")
	}

	ok(t)(SaveHook("", Hook{Name: "h1", Event: "turn-end", Command: "check-cmd", Agents: []string{"claude"}}))
	ok(t)(SaveEnv("", EnvVar{Name: "MY_VAR", Value: "one", Agents: []string{"claude"}}))
	ok(t)(SaveRule("", Rule{Name: "r1", Body: "keep it short", Agents: []string{"claude"}}))
	ok(t)(SaveCommand("", Command{Name: "c1", Description: "desc", Prompt: "run check", Agents: []string{"claude"}}))
	ok(t)(SaveSubagent("", Subagent{Name: "s1", Description: "helper", Prompt: "be helpful", Agents: []string{"claude"}}))

	settings := read(t, filepath.Join(home, ".claude", "settings.json"))
	if !strings.Contains(settings, "check-cmd") || !strings.Contains(settings, "MY_VAR") {
		t.Fatalf("adopted SDK profile without Library override skipped base settings writes: %q", settings)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(home, ".claude", "rules", "r1.md"))); got != "keep it short" {
		t.Fatalf("missing base rule file: %q", got)
	}
	if got := read(t, filepath.Join(home, ".claude", "commands", "c1.md")); !strings.Contains(got, "run check") {
		t.Fatalf("missing base command file: %q", got)
	}
	if got := read(t, filepath.Join(home, ".claude", "agents", "s1.md")); !strings.Contains(got, "be helpful") {
		t.Fatalf("missing base subagent file: %q", got)
	}
}

func TestSDKCustomLibraryGuardsClaudeOverlapAndCindyLeftovers(t *testing.T) {
	if !claudeCode(&Target{Agent: &agent.Agent{ID: "claude", Name: "Claude Code"}}) {
		t.Fatal("built-in claude should remain eligible for claudeCode")
	}
	if claudeCode(&Target{Agent: &agent.Agent{ID: "claude", Name: "Claude Code"}, customSDK: true}) {
		t.Fatal("custom SDK claude should not read base Claude overlap settings")
	}

	home := sandbox(t)
	dir := cindyHere(t, home)
	pi := filepath.Join(dir, "pi-agent-home", "mcp.json")
	body := `{"mcpServers":{"fs":{"command":"npx","args":["-y","@mcp/fs"]}}}`
	write(t, pi, body)
	l := &Library{Applied: map[string]*Applied{"cindy": {MCP: []string{"fs"}}}}
	l.cindyLeftovers(&Target{Agent: &agent.Agent{ID: "cindy", Name: "Cindy"}, customSDK: true}, newBackups(), &Result{})
	if got := read(t, pi); got != body {
		t.Fatalf("custom SDK cindy swept base Cindy leftover file: %q", got)
	}
	l.cindyLeftovers(&Target{Agent: &agent.Agent{ID: "cindy", Name: "Cindy"}}, newBackups(), &Result{})
	assertAbsent(t, pi)
}
