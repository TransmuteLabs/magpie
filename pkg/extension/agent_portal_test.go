package extension

import (
	"encoding/json"
	"testing"
)

func TestAgentPortalRequiresPrivateSameRootService(t *testing.T) {
	manifest := Manifest{
		Schema: ManifestSchema, ID: "test.portal", Version: "1.0.0", Runtime: "exec", Entry: "worker",
		Contract: Contract{Version: APIVersion{Major: 1, Minor: AgentPortalAPIMinor}, Capabilities: []Capability{AgentWiring, ModuleRPC}},
		Agents: []AgentDescriptor{{
			ID: "test-native", Name: "Test native", Profile: &AgentProfile{Target: "test"},
			ConfigFiles: []string{".test/credentials.toml"}, Fields: []AgentField{{Key: "model", Label: "Model"}},
			Portal: &AgentPortal{Service: "portal", Endpoint: "native", ConfigureAction: "portal.configure", KeyPrefix: "sk-magpie-test-"},
		}},
		Services: []ServiceDescriptor{{
			ID: "portal", Runtime: "exec", Entry: "worker", Contract: ServiceContract{ID: "portal", Version: 1},
			Start: "lazy", Methods: []string{"portal.configure"}, Ready: ServiceReady{HTTPEndpoints: []string{"native"}},
		}},
		Actions: []ActionDescriptor{{
			ID: "portal.configure", Component: "portal", Effect: "read", InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
	}
	if err := manifest.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Manifest){
		"prior SDK":        func(m *Manifest) { m.Contract.Version.Minor-- },
		"foreign endpoint": func(m *Manifest) { m.Agents[0].Portal.Endpoint = "other" },
		"public binding": func(m *Manifest) {
			m.Bindings = []BindingDescriptor{{ID: "export", From: PrimaryComponent, Service: "portal", Endpoint: "native"}}
		},
		"configure binding": func(m *Manifest) {
			m.Bindings = []BindingDescriptor{{ID: "export", From: PrimaryComponent, Action: "portal.configure"}}
		},
		"durable write": func(m *Manifest) { m.Actions[0].Effect = "write" },
		"shell launch":  func(m *Manifest) { m.Agents[0].Launch = &AgentLaunch{} },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := manifest.Clone()
			change(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("accepted invalid portal authority")
			}
		})
	}
	if err := manifest.Validate(); err != nil {
		t.Fatal("portal authority was shared across copies", err)
	}
}
