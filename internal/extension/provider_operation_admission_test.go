package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestProviderExecutionProjectsCallerForEveryInput(t *testing.T) {
	trusted := &sdk.ExecuteCaller{Agent: "codex", Name: "Codex", Via: []string{"Remote Magpie"}}
	encodedCaller, err := json.Marshal(trusted)
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"protocol":"chat","model":"report-caller","vendor":{"control":true},"caller":{"agent":"forged"},"Caller":{"agent":"also-forged"}}`)
	typed := sdk.ExecuteRequest{Protocol: "chat", Model: "report-caller", Caller: &sdk.ExecuteCaller{Agent: "forged"}}
	for _, minor := range []int{18, 19} {
		t.Run(fmt.Sprint(minor), func(t *testing.T) {
			manager, original := fixtureManager(t)
			source := fixturePackage(t)
			manifest := original.Manifest.Clone()
			manifest.Version = "2.0.0"
			manifest.Contract = sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: minor}, Capabilities: []sdk.Capability{sdk.OutboundExecutor}}
			manifest.Inbounds, manifest.Agents, manifest.Sessions, manifest.Tools = nil, nil, nil, nil
			catalogTestWriteManifest(t, source, manifest)
			if _, err := manager.Install(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			for _, scenario := range []struct {
				name  string
				input any
				bound bool
				raw   bool
			}{
				{"typed", typed, true, false},
				{"pointer", &typed, true, false},
				{"raw", raw, true, true},
				{"local-management", raw, false, true},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					ctx := t.Context()
					want := ""
					if scenario.bound {
						ctx = WithCaller(ctx, "host-caller", func(context.Context) *sdk.ExecuteCaller { return trusted })
						if minor == 19 {
							want = string(encodedCaller)
						}
					}
					scope := sdk.Scope{Plugin: manifest.ID, Provider: "provider", Operation: "caller-" + scenario.name}
					result, err := manager.Call(ctx, manifest.ID, sdk.MethodProviderExecute, scope, scenario.input, nil)
					if err != nil {
						t.Fatal(err)
					}
					var response struct {
						Params map[string]json.RawMessage `json:"params"`
					}
					if err := json.Unmarshal(result, &response); err != nil {
						t.Fatal(err)
					}
					if string(response.Params["caller"]) != want || response.Params["Caller"] != nil {
						t.Errorf("worker got %s, want caller %q", result, want)
					}
					if scenario.raw && string(response.Params["vendor"]) != `{"control":true}` {
						t.Errorf("worker lost unrelated vendor fields: %s", result)
					}
				})
			}
		})
	}
}

func TestDecisionOperationUsesActualLeaseBeforeJournal(test *testing.T) {
	for _, minor := range []int{5, 6, 7} {
		test.Run(fmt.Sprint(minor), func(test *testing.T) {
			manager, installed := fixtureManager(test)
			source := fixturePackage(test)
			manifest := installed.Manifest.Clone()
			manifest.Version = "2.0.0"
			manifest.Contract = sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: minor},
				Capabilities: []sdk.Capability{sdk.OutboundExecutor, sdk.ModelDiscovery}}
			manifest.Inbounds, manifest.Agents, manifest.Sessions, manifest.Tools = nil, nil, nil, nil
			if minor == 7 {
				manifest.Providers[0].Operations = []sdk.ProviderOperation{sdk.OperationSystemOne}
			}
			catalogTestWriteManifest(test, source, manifest)
			if _, err := manager.Install(test.Context(), source); err != nil {
				test.Fatal(err)
			}
			scope := sdk.Scope{Plugin: manifest.ID, Provider: manifest.Providers[0].ID,
				Operation: "leased-decision-gate", Attempt: 1}
			request := sdk.ExecuteRequest{Protocol: "", Operation: sdk.OperationSystemOne, Model: "model"}
			_, err := manager.Call(test.Context(), manifest.ID, sdk.MethodProviderExecute, scope, request, nil)
			if minor < 7 {
				var refused *sdk.Error
				if !errors.As(err, &refused) || refused.Outcome != "not-started" {
					test.Fatalf("minor %d did not refuse System One before dispatch: %v", minor, err)
				}
				if _, err := manager.Store().Operation(manifest.ID, scope.Operation); err == nil {
					test.Fatal("unnegotiated System One reached durable dispatch")
				}
			} else if err != nil {
				test.Fatalf("negotiated System One did not execute: %v", err)
			}
		})
	}
}

func TestProviderOperationUsesLeasedGenerationBeforeJournal(t *testing.T) {
	manager, original := fixtureManager(t)
	source := fixturePackage(t)
	data, err := os.ReadFile(filepath.Join(source, sdk.ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Contract = sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: 3}, Capabilities: []sdk.Capability{sdk.OutboundExecutor}}
	manifest.Inbounds, manifest.Agents, manifest.Sessions, manifest.Tools = nil, nil, nil, nil
	manifest.Providers[0].Operations = []sdk.ProviderOperation{sdk.OperationEmbeddings}
	manifest.Version = "2.0.0"
	catalogTestWriteManifest(t, source, manifest)
	if _, err := manager.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	old, err := manager.Acquire(t.Context(), original.Manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	manifest.Providers[0].Operations = []sdk.ProviderOperation{sdk.OperationRerank}
	manifest.Version = "3.0.0"
	catalogTestWriteManifest(t, source, manifest)
	if _, err := manager.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	scope := sdk.Scope{Plugin: manifest.ID, Provider: "provider", Operation: "new-generation-refusal", Attempt: 1}
	request := sdk.ExecuteRequest{Protocol: "chat", Operation: sdk.OperationEmbeddings, Model: "model"}
	if _, err := manager.Call(t.Context(), manifest.ID, sdk.MethodProviderExecute, scope, request, nil); err == nil {
		t.Fatal("replacement worker inherited an operation it did not declare")
	}
	if _, err := manager.Store().Operation(manifest.ID, scope.Operation); err == nil {
		t.Fatal("refused operation reached durable dispatch")
	}
	scope.Operation = "pinned-generation-success"
	if _, err := old.Call(t.Context(), sdk.MethodProviderExecute, scope, request, nil); err != nil {
		t.Fatalf("pinned worker lost its own declared operation after replacement: %v", err)
	}
}

func TestRefusalWireLookupUsesPreparedGeneration(t *testing.T) {
	manager, installed := fixtureManager(t)
	id := installed.Manifest.ID
	old, err := manager.Acquire(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	source := fixturePackage(t)
	manifest := installed.Manifest.Clone()
	manifest.Version = "2.0.0"
	catalogTestWriteManifest(t, source, manifest)
	if _, err := manager.Install(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	current, err := manager.Acquire(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	scope := sdk.Scope{Plugin: id, Provider: "provider"}
	selection := func(lease *Lease) context.Context {
		return WithProviderExecuteConfig(t.Context(), lease.Revision(), lease.worker.config, lease.worker.entry.EnableGeneration)
	}
	query := sdk.ModelsRequest{LookupWireModel: &sdk.WireModelLookup{Model: "model", Protocol: "chat", Controls: json.RawMessage(`{}`)}}
	for _, tc := range []struct {
		name     string
		selected *Lease
		held     *Lease
		guard    bool
		wantErr  bool
	}{
		{"changed before lookup", old, nil, true, true}, {"old inbound lease", current, old, true, true}, {"replaced pinned inbound lease", old, old, true, true},
		{"current binding", current, nil, true, false}, {"current inbound lease", current, current, true, false}, {"ordinary discovery", old, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := selection(tc.selected)
			params := sdk.ModelsRequest{}
			if tc.guard {
				ctx = WithModelLookupSelection(ctx)
				params = query
			}
			var err error
			if tc.held != nil {
				_, err = tc.held.Call(ctx, sdk.MethodProviderModels, scope, params, nil)
			} else {
				_, err = manager.Call(ctx, id, sdk.MethodProviderModels, scope, params, nil)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("lookup error=%v, want error=%v", err, tc.wantErr)
			}
		})
	}
}
