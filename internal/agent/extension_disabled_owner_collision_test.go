package agent

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func writeDisabledOwnerBinding(t *testing.T, home string, phase string, desc sdk.AgentDescriptor) {
	t.Helper()
	var snapshots []extension.ActionSettingFile
	for _, path := range desc.ConfigFiles {
		snapshots = append(snapshots, extension.ActionSettingFile{
			Path:       path,
			Exists:     false,
			BeforeHash: extension.MissingActionHash,
		})
	}
	record := extensionBindingRecord{
		Plugin:     "disabled.owner",
		Agent:      desc.ID,
		Home:       home,
		Revision:   1,
		Phase:      phase,
		Descriptor: desc,
		Bin:        desc.Bin,
		Values:     map[string]string{},
		Before:     snapshots,
		Applied:    snapshots,
	}
	key := extensionBindingKey(home, record.Plugin, record.Agent)
	if err := extensionBindingWrite(extensionBindingLedger{
		Schema:  1,
		Records: map[string]extensionBindingRecord{key: record},
	}); err != nil {
		t.Fatalf("write binding ledger: %v", err)
	}
}

func TestExtensionAgentsDisabledOwnerPreemptsCollidingInstalledPlugin(t *testing.T) {
	t.Run("alias_collision", func(t *testing.T) {
		competing := sdk.AgentDescriptor{
			ID:          "competing-alias",
			Name:        "Competing Alias",
			Aliases:     []string{"dv"},
			ConfigFiles: []string{".competing-alias.json"},
		}
		installAgentActionFixture(t, competing)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		owner := sdk.AgentDescriptor{
			ID:          "disabled-alias",
			Name:        "Disabled Alias",
			Aliases:     []string{"dv"},
			ConfigFiles: []string{".disabled-alias.json"},
		}
		writeDisabledOwnerBinding(t, home, "owned", owner)

		all := All()
		if slices.ContainsFunc(all, func(a *Agent) bool { return a.ID == competing.ID }) {
			t.Fatalf("competing plugin %q remained in All() despite active alias owner", competing.ID)
		}
		got, err := Find("dv")
		if err != nil || got.ID != owner.ID {
			t.Fatalf("Find(dv) = %v, %v; want %q", got, err, owner.ID)
		}
		if msg := PluginErrors()["fixture.agent"]; !strings.Contains(msg, "conflicts with active binding") {
			t.Fatalf("PluginErrors()[fixture.agent] = %q, want conflict error", msg)
		}
	})

	t.Run("profile_target_collision", func(t *testing.T) {
		competing := sdk.AgentDescriptor{
			ID:          "competing-profile",
			Name:        "Competing Profile",
			Profile:     &sdk.AgentProfile{Target: "codex"},
			ConfigFiles: []string{".competing-profile.json"},
		}
		installAgentActionFixture(t, competing)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		owner := sdk.AgentDescriptor{
			ID:          "disabled-profile",
			Name:        "Disabled Profile",
			Profile:     &sdk.AgentProfile{Target: "codex"},
			ConfigFiles: []string{".disabled-profile.json"},
		}
		writeDisabledOwnerBinding(t, home, "owned", owner)

		all := All()
		if slices.ContainsFunc(all, func(a *Agent) bool { return a.ID == competing.ID }) {
			t.Fatalf("competing profile plugin %q remained in All() despite active target owner", competing.ID)
		}
		if !slices.ContainsFunc(all, func(a *Agent) bool { return a.ID == owner.ID }) {
			t.Fatalf("active disabled owner %q missing from All()", owner.ID)
		}
		if msg := PluginErrors()["fixture.agent"]; !strings.Contains(msg, "conflicts with active binding") {
			t.Fatalf("PluginErrors()[fixture.agent] = %q, want conflict error", msg)
		}
	})

	t.Run("launch_bin_collision", func(t *testing.T) {
		competing := sdk.AgentDescriptor{
			ID:     "competing-launch",
			Name:   "Competing Launch",
			Bin:    "shared-cli",
			Launch: &sdk.AgentLaunch{Env: map[string]string{"SHARED_URL": "{gateway}"}},
		}
		installAgentActionFixture(t, competing)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		owner := sdk.AgentDescriptor{
			ID:     "disabled-launch",
			Name:   "Disabled Launch",
			Bin:    "shared-cli",
			Launch: &sdk.AgentLaunch{Env: map[string]string{"SHARED_URL": "{gateway}"}},
		}
		writeDisabledOwnerBinding(t, home, "owned", owner)

		all := All()
		if slices.ContainsFunc(all, func(a *Agent) bool { return a.ID == competing.ID }) {
			t.Fatalf("competing launch plugin %q remained in All() despite active bin owner", competing.ID)
		}
		if !slices.ContainsFunc(all, func(a *Agent) bool { return a.ID == owner.ID }) {
			t.Fatalf("active disabled launch owner %q missing from All()", owner.ID)
		}
		if msg := PluginErrors()["fixture.agent"]; !strings.Contains(msg, "conflicts with active binding") {
			t.Fatalf("PluginErrors()[fixture.agent] = %q, want conflict error", msg)
		}
	})

	t.Run("disconnected_record_does_not_suppress_installed_plugin", func(t *testing.T) {
		competing := sdk.AgentDescriptor{
			ID:          "installed-after-disconnect",
			Name:        "Installed After Disconnect",
			Aliases:     []string{"dv"},
			ConfigFiles: []string{".installed-after-disconnect.json"},
		}
		installAgentActionFixture(t, competing)
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		owner := sdk.AgentDescriptor{
			ID:          "disconnected-owner",
			Name:        "Disconnected Owner",
			Aliases:     []string{"dv"},
			ConfigFiles: []string{".disconnected-owner.json"},
		}
		writeDisabledOwnerBinding(t, home, "disconnected", owner)

		got, err := Find("dv")
		if err != nil || got.ID != competing.ID {
			t.Fatalf("Find(dv) = %v, %v; want %q", got, err, competing.ID)
		}
		if msg := PluginErrors()["fixture.agent"]; msg != "" {
			t.Fatalf("disconnected record produced conflict error: %q", msg)
		}
	})
}
