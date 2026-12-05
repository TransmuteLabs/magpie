package extension

import (
	"errors"
	"slices"
	"strings"
)

const AgentPortalAPIMinor = 26

// AgentPortal declares one private HTTP endpoint owned by the agent's package.
type AgentPortal struct {
	Service         string `json:"service"`
	Endpoint        string `json:"endpoint"`
	ConfigureAction string `json:"configureAction"`
	KeyPrefix       string `json:"keyPrefix"`
}

// AgentPortalConfigure is sent exclusively over the component's module RPC.
type AgentPortalConfigure struct {
	Revision   string `json:"revision"`
	Gateway    string `json:"gateway"`
	GatewayKey string `json:"gatewayKey"`
	PortalKey  string `json:"portalKey"`
	Model      string `json:"model"`
}

func validateAgentPortal(manifest Manifest, agent AgentDescriptor) error {
	portal := agent.Portal
	if portal == nil {
		return nil
	}
	if manifest.Contract.Version.Minor < AgentPortalAPIMinor || !manifest.Contract.Has(ModuleRPC) ||
		agent.Profile == nil || len(agent.ConfigFiles) == 0 ||
		!slices.ContainsFunc(agent.Fields, func(field AgentField) bool { return field.Key == "model" }) ||
		agent.Launch != nil {
		return errors.New("agent portal requires SDK 1.26, a direct agent profile, configuration files and a model field")
	}
	if !strings.HasPrefix(portal.KeyPrefix, "sk-magpie-") || !strings.HasSuffix(portal.KeyPrefix, "-") ||
		len(portal.KeyPrefix) > 64 || strings.ContainsFunc(portal.KeyPrefix, func(r rune) bool {
		return r != '-' && (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		return errors.New("invalid agent portal key prefix")
	}
	if !slices.ContainsFunc(manifest.Services, func(service ServiceDescriptor) bool {
		return service.ID == portal.Service && slices.Contains(service.Ready.HTTPEndpoints, portal.Endpoint) &&
			slices.Contains(service.Methods, portal.ConfigureAction)
	}) {
		return errors.New("agent portal must declare a private service endpoint and configure action")
	}
	action, found := manifest.ResolveAction(portal.ConfigureAction)
	if !found || action.Component != portal.Service || action.Effect != "read" ||
		slices.ContainsFunc(manifest.Bindings, func(binding BindingDescriptor) bool {
			return binding.Action == portal.ConfigureAction || binding.Service == portal.Service && binding.Endpoint == portal.Endpoint
		}) {
		return errors.New("agent portal configuration and endpoint must be private to the host")
	}
	for _, other := range manifest.Agents {
		if other.ID != agent.ID && other.Portal != nil && other.Portal.Service == portal.Service {
			return errors.New("agent portal service must have a single declared agent")
		}
	}
	return nil
}
