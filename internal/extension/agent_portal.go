package extension

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// ConfigureAgentPortal configures only the leased agent's declared component.
// Credentials cross the worker RPC channel and are never part of readiness.
func (lease *Lease) ConfigureAgentPortal(ctx context.Context, id string, config sdk.AgentPortalConfigure) (WindowServiceTarget, context.Context, error) {
	manifest := lease.worker.entry.Manifest
	index := slices.IndexFunc(manifest.Agents, func(agent sdk.AgentDescriptor) bool { return agent.ID == id })
	if index < 0 || manifest.Agents[index].Portal == nil || lease.group == nil {
		return WindowServiceTarget{}, nil, errors.New("agent portal is not declared")
	}
	if err := lease.CheckCurrent(ctx); err != nil {
		return WindowServiceTarget{}, nil, err
	}
	portal := manifest.Agents[index].Portal
	action, ok := manifest.ResolveAction(portal.ConfigureAction)
	if !ok || action.Component != portal.Service || action.Effect != "read" {
		return WindowServiceTarget{}, nil, errors.New("agent portal configuration action is unavailable")
	}
	group := lease.group
	client, err := group.actionClient(ctx, action)
	if err != nil {
		return WindowServiceTarget{}, nil, err
	}
	ready, err := group.readyService(ctx, portal.Service)
	if err != nil {
		return WindowServiceTarget{}, nil, err
	}
	endpoint := ready.Endpoints[portal.Endpoint]
	if ready.Instance == "" || ready.Component != portal.Service || ready.ConfigVersion != lease.ConfigVersion() ||
		!componentLoopbackEndpoint(endpoint) {
		return WindowServiceTarget{}, nil, errors.New("agent portal service readiness changed")
	}
	input, err := json.Marshal(config)
	if err != nil {
		return WindowServiceTarget{}, nil, err
	}
	call, cancel := group.callContext(ctx)
	defer cancel()
	call = group.withAuthority(call, portal.Service, "read")
	call = context.WithValue(call, hostAuthorityKey{}, hostAuthority{manifest: manifest, method: sdk.MethodModuleCall})
	scope := sdk.Scope{Plugin: manifest.ID}
	result, err := group.invoke(client, call, sdk.MethodModuleCall, scope, nil,
		sdk.ModuleCallRequest{Action: action.ID, Input: input},
		func(Event) error { return errors.New("agent portal configuration must be unary") })
	var configured struct {
		Revision string `json:"revision"`
	}
	if err != nil || !decodeHostParams(result, &configured) || configured.Revision != config.Revision {
		return WindowServiceTarget{}, nil, errors.New("agent portal configuration failed")
	}
	if err := lease.CheckCurrent(ctx); err != nil {
		return WindowServiceTarget{}, nil, err
	}
	return WindowServiceTarget{URL: endpoint, Instance: ready.Instance, Component: ready.Component, ConfigVersion: ready.ConfigVersion}, lease.ctx, nil
}
