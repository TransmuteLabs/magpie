package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func main() {
	raw, err := os.ReadFile(sdk.ManifestFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	module := sdk.Module{
		Manifest: manifest,
		Handlers: map[string]sdk.Handler{
			sdk.MethodAgentInspect: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
				var request sdk.AgentInspectRequest
				if err := json.Unmarshal(call.Params, &request); err != nil {
					return nil, err
				}
				if request.Binding == nil {
					return sdk.AgentInspectResult{}, nil
				}
				return sdk.AgentInspectResult{
					Connected: request.Binding.Connected,
					Values:    request.Binding.Clone().Values,
				}, nil
			},
			sdk.MethodAgentPlan: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
				var request sdk.AgentPlanRequest
				if err := json.Unmarshal(call.Params, &request); err != nil {
					return nil, err
				}
				if request.Binding == nil {
					return nil, errors.New("missing binding")
				}
				change := &sdk.AgentBindingChange{
					Revision:  request.Binding.Revision,
					Connected: request.Binding.Connected,
					Values:    request.Binding.Clone().Values,
				}
				switch request.Action {
				case "connect", "sync":
					change.Connected = true
				case "disconnect":
					change.Connected = false
				}
				return sdk.AgentPlan{Binding: change}, nil
			},
			sdk.MethodSessionSourceRead: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
				request, err := sdk.DecodeSessionSourceRequest(manifest, call.Params)
				if err != nil {
					return nil, err
				}
				if request.Mode != "summary" {
					return nil, fmt.Errorf("unexpected fixture read mode %q", request.Mode)
				}
				if len(request.Documents) == 0 {
					return nil, errors.New("missing session document")
				}
				line := bytes.TrimSpace(bytes.Split(request.Documents[0].Body, []byte("\n"))[0])
				var row struct {
					Cwd string `json:"cwd"`
				}
				if err := json.Unmarshal(line, &row); err != nil {
					return nil, err
				}
				return sdk.SessionSourceReadResult{
					Mode:      request.Mode,
					SessionID: request.Locator.SessionID,
					Summary: &sdk.SessionSourceSummary{
						Title: "Resume fixture",
						Cwd:   row.Cwd,
						Start: "2026-11-12T12:00:00Z",
						Last:  "2026-11-12T12:00:00Z",
					},
				}, nil
			},
		},
	}
	if err := sdk.Serve(context.Background(), os.Stdin, os.Stdout, module); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
}
