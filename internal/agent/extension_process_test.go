package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestOwnedProcessAgentResolutionUsesCurrentBindingAndLiteralArgv(t *testing.T) {
	descriptor := launchAgentDescriptor()
	descriptor.Fields = []sdk.AgentField{{Key: "model", Label: "Model"}}
	descriptor.Launch.Model = "--model"
	host, home := launchAgentFixture(t, descriptor)
	owned, err := Find(descriptor.ID)
	if err != nil {
		t.Fatal(err)
	}
	recipe := sdk.AgentProcessRecipe{ID: "native", Agent: descriptor.ID, Argv: []string{"app-server", "--stdio", `';$(never-run)`}}
	lease, err := host.Acquire(t.Context(), "fixture.agent")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := ResolveExtensionProcess(t.Context(), lease, recipe, home, 73); err == nil {
		t.Fatal("a disconnected profile granted process authority")
	}
	if _, err := owned.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	launch, err := ResolveExtensionProcess(t.Context(), lease, recipe, home, 73)
	if err != nil {
		t.Fatal("current ordinary agent binding could not resolve its process", err)
	}
	start := owned.Start()
	expected := append(slices.Clone(start.Args), start.Flag, start.Model)
	expected = append(expected, recipe.Argv...)
	if !slices.Equal(launch.Recipe.Argv, expected) || launch.Executable != filepath.Join(home, "bin", descriptor.Bin) ||
		launch.Profile != descriptor.ID || launch.RouteID != 73 || launch.Revision == "" {
		t.Fatalf("process launch changed the ordinary binding or literal arguments: %+v", launch)
	}
	for _, variable := range start.Env {
		if !slices.Contains(launch.Env, variable) {
			t.Fatal("process launch dropped an existing host-owned launch variable")
		}
	}
	if err := owned.Field("model").Set("magpie/changed"); err != nil {
		t.Fatal(err)
	}
	if err := launch.Check(t.Context()); err == nil {
		t.Fatal("a retained process grant adopted a newer profile model")
	}
}

func TestOwnedProcessAgentResolutionRejectsChangedOwnedFiles(t *testing.T) {
	descriptor := launchAgentDescriptor()
	descriptor.ConfigFiles = []string{".owned-process/config.json"}
	descriptor.Launch.Args = map[string]string{"--config": "{config}"}
	host, home := launchAgentFixture(t, descriptor)
	owned, err := Find(descriptor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owned.ConnectHow(); err != nil {
		t.Fatal(err)
	}
	lease, err := host.Acquire(t.Context(), "fixture.agent")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	launch, err := ResolveExtensionProcess(t.Context(), lease,
		sdk.AgentProcessRecipe{ID: "native", Agent: descriptor.ID, Argv: []string{"app-server", "--stdio"}}, home, 74)
	if err != nil {
		t.Fatal(err)
	}
	release, err := launch.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := os.WriteFile(filepath.Join(home, ".owned-process/config.json"), []byte(`{"personal":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := launch.Check(context.Background()); err == nil {
		t.Fatal("changed file-plan content retained process authority")
	}
}

func TestOwnedProcessAgentResolutionRefusesPackagedAndManagedLaunches(t *testing.T) {
	cases := []struct {
		name       string
		minor      int
		descriptor sdk.AgentDescriptor
		wantErr    string
	}{
		{
			name:  "standalone packaged executable",
			minor: sdk.AgentLaunchExecutableAPIMinor,
			descriptor: sdk.AgentDescriptor{
				ID:   "fixture-packaged",
				Name: "Fixture packaged",
				Bin:  "fixture-packaged",
				Launch: &sdk.AgentLaunch{
					Executable: "bin/launcher",
					Env:        map[string]string{"FIXTURE_URL": "{url}"},
				},
			},
			wantErr: "packaged agent executable",
		},
		{
			name:  "standalone managed profile",
			minor: sdk.AgentLaunchExecutableAPIMinor,
			descriptor: sdk.AgentDescriptor{
				ID:   "fixture-managed",
				Name: "Fixture managed",
				Bin:  "fixture-managed",
				Launch: &sdk.AgentLaunch{
					Executable:     "bin/launcher",
					ManagedProfile: true,
				},
			},
			wantErr: "managed agent profile",
		},
		{
			name:  "profiled packaged executable",
			minor: sdk.AgentProfileExecutableAPIMinor,
			descriptor: sdk.AgentDescriptor{
				ID:      "fixture-profile-packaged",
				Name:    "Fixture profile packaged",
				Bin:     "opencode",
				Profile: &sdk.AgentProfile{Target: "opencode"},
				Launch: &sdk.AgentLaunch{
					Executable: "bin/launcher",
					Env:        map[string]string{"OPENCODE_CONFIG": "{config}"},
				},
			},
			wantErr: "packaged agent executable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			host, source := prepareAgentWorkerFixture(t, ctx, tc.descriptor, "../extension/testdata/actionworker", tc.minor)
			launcher := filepath.Join(source, filepath.FromSlash(tc.descriptor.Launch.Executable))
			if err := os.MkdirAll(filepath.Dir(launcher), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			entry, err := host.Install(ctx, source)
			if err != nil {
				t.Fatal(err)
			}
			home, _ := os.UserHomeDir()
			binDir := filepath.Join(home, "bin")
			if err := os.MkdirAll(binDir, 0o700); err != nil {
				t.Fatal(err)
			}
			pathBinary := filepath.Join(binDir, tc.descriptor.Bin)
			if err := os.WriteFile(pathBinary, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			lease, err := host.Acquire(ctx, entry.Manifest.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			record := extensionBindingRecord{
				Plugin:          entry.Manifest.ID,
				Agent:           tc.descriptor.ID,
				Home:            home,
				Phase:           "owned",
				Revision:        1,
				PackageRevision: lease.Revision(),
				ConfigVersion:   lease.ConfigVersion(),
				Descriptor:      tc.descriptor,
				Bin:             tc.descriptor.Bin,
				Values:          map[string]string{},
				RecoverySafe:    true,
			}
			ledger := extensionBindingLedger{
				Schema:  1,
				Records: map[string]extensionBindingRecord{extensionBindingKey(home, entry.Manifest.ID, tc.descriptor.ID): record},
			}
			if err := extensionBindingWrite(ledger); err != nil {
				t.Fatal(err)
			}
			recipe := sdk.AgentProcessRecipe{
				ID:    "native",
				Agent: tc.descriptor.ID,
				Argv:  []string{"app-server", "--stdio"},
			}
			if launch, err := ResolveExtensionProcess(ctx, lease, recipe, home, 75); err == nil {
				t.Fatalf("ResolveExtensionProcess accepted %s and fell back to %q", tc.name, launch.Executable)
			} else if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ResolveExtensionProcess(%s) error = %q, want substring %q", tc.name, err.Error(), tc.wantErr)
			}
		})
	}
}
