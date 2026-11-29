package library

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/agent"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func syntheticBindingKey(home, plugin, id string) string {
	if canonical, err := filepath.EvalSymlinks(home); err == nil {
		home = canonical
	}
	if runtime.GOOS == "windows" {
		home = strings.ToLower(home)
	}
	raw, _ := json.Marshal([]string{filepath.Clean(home), plugin, id})
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func writeSyntheticOwnedLedger(t *testing.T, home, target, plugin, agentID, phase string) {
	t.Helper()
	descriptor := sdk.AgentDescriptor{
		ID:      agentID,
		Name:    "Synthetic Owner",
		Bin:     agentID,
		Profile: &sdk.AgentProfile{Target: target},
		Launch:  &sdk.AgentLaunch{},
	}
	record := map[string]any{
		"plugin":          plugin,
		"agent":           agentID,
		"home":            home,
		"revision":        1,
		"phase":           phase,
		"descriptor":      descriptor,
		"bin":             agentID,
		"packageRevision": "rev-1",
		"configVersion":   "cfg-1",
		"values":          map[string]string{},
		"before":          []any{},
		"applied":         []any{},
		"shells":          []any{},
		"recoverySafe":    true,
	}
	ledger := map[string]any{
		"schema": 1,
		"records": map[string]any{
			syntheticBindingKey(home, plugin, agentID): record,
		},
	}
	raw, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(settings.Dir(), "sdk-agent-bindings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPutAgentFilesRespectsSDKOwnershipAndKeepsUnownedSiblings(t *testing.T) {
	h := sandbox(t)
	claudePath := filepath.Join(h, ".claude/settings.json")
	codexPath := filepath.Join(h, ".codex/config.toml")
	piPath := filepath.Join(agent.PiDir(h), "settings.json")
	write(t, claudePath, `{"theme": "light", "permissions": {"allow": ["Bash(git:*)"]}}`)
	codexBefore := "model = \"o3\"\napproval_policy = \"never\"\n"
	write(t, codexPath, codexBefore)
	write(t, piPath, `{"theme": "light"}`)
	writeSyntheticOwnedLedger(t, h, "codex", "fixture.owner", "fixture-codex", "owned")

	res, err := PutAgentFiles([]AgentFile{
		{Agent: "claude", Keys: []AgentKey{
			{Path: []string{"theme"}, Value: json.RawMessage(`"dark"`)},
			{Path: []string{"permissions", "allow"}, Value: json.RawMessage(`["Read(~/x)"]`), Merge: true},
		}},
		{Agent: "codex", Keys: []AgentKey{
			{Path: []string{"approval_policy"}, Value: json.RawMessage(`"on-request"`)},
			{Path: []string{"sandbox_mode"}, Value: json.RawMessage(`"workspace-write"`)},
		}},
		{Agent: "pi", Keys: []AgentKey{
			{Path: []string{"theme"}, Value: json.RawMessage(`"dark"`)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(slices.Sorted(slices.Values(res.Written)), []string{"claude", "pi"}) {
		t.Fatalf("written = %v, want [claude pi]", res.Written)
	}
	if len(res.Problems) != 1 || res.Problems[0].Agent != "codex" || res.Problems[0].What != "settings" ||
		!strings.Contains(res.Problems[0].Error, "owned by SDK profile fixture-codex") {
		t.Fatalf("problems = %+v", res.Problems)
	}
	codexAfter, err := os.ReadFile(codexPath)
	if err != nil || string(codexAfter) != codexBefore {
		t.Fatalf("owned codex config changed: %q", codexAfter)
	}
	if res.Backup == "" {
		t.Fatal("expected backup for unowned siblings")
	}
	if _, err := os.Stat(filepath.Join(res.Backup, "codex", "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("owned codex created an unexpected backup: %v", err)
	}
	claudeAfter, err := os.ReadFile(claudePath)
	if err != nil || !strings.Contains(string(claudeAfter), `"dark"`) || !strings.Contains(string(claudeAfter), `Read(~/x)`) {
		t.Fatalf("unowned claude settings not updated: %s", claudeAfter)
	}
	piAfter, err := os.ReadFile(piPath)
	if err != nil || !strings.Contains(string(piAfter), `"dark"`) {
		t.Fatalf("unowned pi settings not updated: %s", piAfter)
	}
}

func TestPutAgentFilesFailsClosedOnPendingAndCorruptOwnershipLedger(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		h := sandbox(t)
		claudePath := filepath.Join(h, ".claude/settings.json")
		codexPath := filepath.Join(h, ".codex/config.toml")
		claudeBefore := `{"theme": "light"}`
		write(t, claudePath, claudeBefore)
		write(t, codexPath, "approval_policy = \"never\"\n")
		writeSyntheticOwnedLedger(t, h, "claude", "fixture.owner", "fixture-claude", "pending")

		res, err := PutAgentFiles([]AgentFile{
			{Agent: "claude", Keys: []AgentKey{{Path: []string{"theme"}, Value: json.RawMessage(`"dark"`)}}},
			{Agent: "codex", Keys: []AgentKey{{Path: []string{"approval_policy"}, Value: json.RawMessage(`"on-request"`)}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Written, []string{"codex"}) {
			t.Fatalf("written = %v, want [codex]", res.Written)
		}
		if len(res.Problems) != 1 || res.Problems[0].Agent != "claude" {
			t.Fatalf("problems = %+v", res.Problems)
		}
		if got, _ := os.ReadFile(claudePath); string(got) != claudeBefore {
			t.Fatalf("pending-owned claude file changed: %s", got)
		}
		if got, _ := os.ReadFile(codexPath); !strings.Contains(string(got), `approval_policy = "on-request"`) {
			t.Fatalf("unowned codex was not updated: %s", got)
		}
	})

	t.Run("corrupt", func(t *testing.T) {
		h := sandbox(t)
		claudePath := filepath.Join(h, ".claude/settings.json")
		codexPath := filepath.Join(h, ".codex/config.toml")
		claudeBefore := `{"theme": "light"}`
		codexBefore := "approval_policy = \"never\"\n"
		write(t, claudePath, claudeBefore)
		write(t, codexPath, codexBefore)
		ledgerPath := filepath.Join(settings.Dir(), "sdk-agent-bindings.json")
		if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ledgerPath, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}

		res, err := PutAgentFiles([]AgentFile{
			{Agent: "claude", Keys: []AgentKey{{Path: []string{"theme"}, Value: json.RawMessage(`"dark"`)}}},
			{Agent: "codex", Keys: []AgentKey{{Path: []string{"approval_policy"}, Value: json.RawMessage(`"on-request"`)}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Written) != 0 || res.Backup != "" || len(res.Problems) != 2 {
			t.Fatalf("corrupt ledger did not fail closed: %+v", res)
		}
		if got, _ := os.ReadFile(claudePath); string(got) != claudeBefore {
			t.Fatalf("claude changed under corrupt ledger: %s", got)
		}
		if got, _ := os.ReadFile(codexPath); string(got) != codexBefore {
			t.Fatalf("codex changed under corrupt ledger: %s", got)
		}
	})
}
