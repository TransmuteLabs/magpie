package extension

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/filelock"
	"github.com/yetone/magpie/internal/netproxy"
	sdk "github.com/yetone/magpie/pkg/extension"
	codec "github.com/yetone/magpie/pkg/protocolext"
)

func rawWorkerHelper(methods ...string) {
	body, err := os.ReadFile(sdk.ManifestFile)
	if err != nil {
		os.Exit(1)
	}
	var manifest sdk.Manifest
	if json.Unmarshal(body, &manifest) != nil {
		os.Exit(1)
	}
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 4096), sdk.MaxFrameBytes+1)
	output := json.NewEncoder(os.Stdout)
	var ready *sdk.ComponentReadyResult
	for input.Scan() {
		var frame sdk.Frame
		if json.Unmarshal(input.Bytes(), &frame) != nil {
			os.Exit(1)
		}
		var result any
		switch frame.Method {
		case sdk.MethodDescribe:
			result = manifest.Public()
		case sdk.MethodComponentConfigure:
			var configuration sdk.ComponentConfigureRequest
			if json.Unmarshal(frame.Params, &configuration) != nil {
				os.Exit(1)
			}
			ready = &sdk.ComponentReadyResult{
				Component: configuration.Component, Contract: configuration.Contract, Instance: configuration.Instance,
				ConfigVersion: configuration.Config.Version, Endpoints: map[string]string{},
			}
			result = ready
		case sdk.MethodComponentReady:
			if ready == nil {
				os.Exit(1)
			}
			result = ready
		case sdk.MethodComponentStop:
			ready = nil
			result = struct{}{}
		case sdk.MethodLedgerObserve, sdk.MethodRequestObserve:
			if !slices.Contains(methods, frame.Method) || ready == nil {
				os.Exit(1)
			}
			result = struct{}{}
			var payload struct {
				Model     string `json:"model"`
				RequestID string `json:"requestId"`
			}
			if json.Unmarshal(frame.Params, &payload) != nil {
				os.Exit(1)
			}
			if payload.Model == "bad" || payload.RequestID == "bad" {
				result = map[string]int{"input": 999}
			}
		case sdk.MethodProviderUsage:
			var request sdk.UsageRequest
			if !slices.Contains(methods, frame.Method) || ready == nil || json.Unmarshal(frame.Params, &request) != nil {
				os.Exit(1)
			}
			window := map[string]any{"name": "daily", "used": 12, "resetsAt": int64(253402300799999)}
			report := map[string]any{"revision": request.Revision, "windows": []any{window}}
			switch frame.Scope.Session {
			case "reset-out-of-range":
				window["resetsAt"] = int64(253402300800000)
			case "null-reset":
				window["resetsAt"] = nil
			case "null-window-as-of":
				window["asOf"] = nil
			case "null-result-as-of":
				report["asOf"] = nil
			}
			result = report
		case sdk.MethodToolCall:
			if !slices.Contains(methods, frame.Method) || manifest.Contract.Version.Minor >= 1 && ready == nil {
				os.Exit(1)
			}
			// Complete control RPCs before simulating a payload handler that
			// stops reading stdin, including its ACK and cancellation frames.
			body, _ := json.Marshal(ready)
			if output.Encode(sdk.Frame{Kind: "event", ID: frame.ID, Seq: 1, Event: "ready", Data: body}) != nil {
				return
			}
			for {
				time.Sleep(time.Hour)
			}
		default:
			os.Exit(1)
		}
		body, err := json.Marshal(result)
		if err != nil || output.Encode(sdk.Frame{Kind: "result", ID: frame.ID, Result: body}) != nil {
			return
		}
	}
}

func helperModule() sdk.Module {
	var manifest sdk.Manifest
	if b, err := os.ReadFile(sdk.ManifestFile); err != nil || json.Unmarshal(b, &manifest) != nil {
		panic("missing fixture manifest")
	}
	handlers := map[string]sdk.Handler{
		sdk.MethodProviderExecute: func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			var request sdk.ExecuteRequest
			if json.Unmarshal(call.Params, &request) != nil {
				return nil, errors.New("bad fixture request")
			}
			var options map[string]json.RawMessage
			if json.Unmarshal(request.Options, &options) == nil && len(options["requestPolicy"]) > 0 {
				decisions, err := fixtureRequestPolicy(ctx, call, stream, options["requestPolicy"])
				return map[string]any{"outcome": "completed", "decisions": decisions}, err
			}
			if request.Model == "reject" {
				return nil, &sdk.Error{Code: "unavailable", Message: "fixture refused before execution", Outcome: "not-started"}
			}
			if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
				return nil, err
			}
			if request.Model == "report-caller" {
				return map[string]any{"outcome": "completed", "params": call.Params}, nil
			}
			if request.Model == "crash" {
				os.Exit(23)
			}
			if err := stream.Emit(ctx, "headers", sdk.HeadersEvent{Status: 200, Headers: http.Header{"Content-Type": {"application/json"}}}); err != nil {
				return nil, err
			}
			if count, measured := strings.CutPrefix(request.Model, "fixture-stream-"); measured {
				var auth struct {
					StreamFixture bool `json:"streamFixture"`
				}
				if json.Unmarshal(call.Auth, &auth) != nil || !auth.StreamFixture {
					return nil, errors.New("selected fixture credentials did not reach the worker")
				}
				chunks, err := strconv.Atoi(count)
				if err != nil || chunks < 0 || chunks > 500 {
					return nil, errors.New("bad fixture chunk count")
				}
				for index := range chunks {
					if err := stream.Emit(ctx, "data", []byte(strconv.Itoa(index))); err != nil {
						return nil, err
					}
				}
				return sdk.ExecuteResult{Outcome: "completed"}, nil
			}
			answer := []byte(`{"id":"fixture","choices":[{"message":{"role":"assistant","content":"hello from worker"},"finish_reason":"stop"}]}`)
			if err := stream.Emit(ctx, "data", answer); err != nil {
				return nil, err
			}
			if request.Model == "bounded-host-call" || request.Model == "chained-host-call" {
				// A trailing host service under the handler's own deadline, the
				// way a plugin reports its final diagnostic.
				bounded, cancel := context.WithTimeout(ctx, trailingHostDeadline)
				var value sdk.StateValue
				_ = stream.HostCall(bounded, sdk.MethodStateGet, sdk.StateGetRequest{Key: "trailing"}, &value)
				cancel()
			}
			if request.Model == "persist-state" || request.Model == "chained-host-call" {
				// State written after the reply's output, the way devin
				// records where a native reply came from. After a bounded
				// service it is also the call's next service of that lane.
				var value sdk.StateValue
				if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: "origins"}, &value); err != nil {
					return nil, err
				}
				var swapped sdk.StateCASResult
				if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{
					Key: "origins", Version: value.Version, Value: json.RawMessage(`"recorded"`),
				}, &swapped); err != nil {
					return nil, err
				}
				if !swapped.Swapped {
					return nil, errors.New("fixture state write was refused")
				}
			}
			return sdk.ExecuteResult{Outcome: "completed", Usage: &sdk.Usage{InputTokens: 3, OutputTokens: 4}}, nil
		},
		sdk.MethodProviderModels: func(context.Context, sdk.Call, *sdk.Stream) (any, error) {
			return sdk.ModelsResult{Models: []sdk.Model{{ID: "model", Name: "Fixture", ContextWindow: 65536}}}, nil
		},
		sdk.MethodProviderUsage: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var request sdk.UsageRequest
			_ = json.Unmarshal(call.Params, &request)
			if call.Scope.Session == "fixture-usage-wire" {
				if call.Scope.Account == "" {
					if len(call.Auth) != 0 {
						return nil, errors.New("unscoped usage received account credentials")
					}
				} else {
					var auth struct {
						Marker string `json:"usageFixture"`
					}
					if json.Unmarshal(call.Auth, &auth) != nil || auth.Marker != "rotated" {
						return nil, errors.New("scoped usage did not receive the selected credentials")
					}
				}
				if manifest.Contract.Version.Minor >= 4 && len(request.Credentials) != 0 && string(request.Credentials) != "null" {
					return nil, errors.New("usage received credentials in params")
				}
			}
			return sdk.UsageResult{Revision: request.Revision, Windows: []sdk.UsageWindow{{Name: "daily", Used: 12}}}, nil
		},
		sdk.MethodAuthStart: func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			var request sdk.AuthStartRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			if request.Method == "stateful" {
				var result sdk.StateCASResult
				if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{
					Key: "auth.continuation", Version: "0", Value: json.RawMessage(`"started"`),
				}, &result); err != nil {
					return nil, err
				}
				if !result.Swapped {
					return nil, errors.New("auth continuation already exists")
				}
			}
			return sdk.AuthStartResult{UserCode: "fixture-code", Continuation: json.RawMessage(`{"nonce":"fixture"}`)}, nil
		},
		sdk.MethodAuthFinish: func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			var request sdk.AuthFinishRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			if request.Code == "stateful" {
				if err := fixtureAuthContinuation(ctx, stream, "started", "finished"); err != nil {
					return nil, err
				}
			}
			return sdk.AuthResult{ID: "account", Credentials: json.RawMessage(`{"token":"only-this-account"}`)}, nil
		},
		sdk.MethodAuthRefresh: fixtureAuthRefresh,
		sdk.MethodAuthLogout: func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			if call.Scope.Session == "stateful-auth" {
				if err := fixtureAuthContinuation(ctx, stream, "finished", "logged-out"); err != nil {
					return nil, err
				}
			}
			return map[string]bool{"ok": true}, nil
		},
		sdk.MethodOperationStatus: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			return sdk.OperationResult{OperationID: call.Scope.Operation, Outcome: "completed"}, nil
		},
		sdk.MethodOperationCancel: func(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
			target := call.Scope.Operation
			if manifest.Contract.Version.Minor >= 4 {
				var request sdk.OperationRequest
				_ = json.Unmarshal(call.Params, &request)
				target = request.OperationID
				if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
					return nil, err
				}
			}
			return sdk.OperationResult{OperationID: target, Outcome: "canceled"}, nil
		},
		sdk.MethodToolCall:       fixtureTool,
		sdk.MethodLedgerObserve:  fixtureLedger,
		sdk.MethodRequestObserve: fixtureRequestObservation,
		sdk.MethodAgentPlan: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			return sdk.AgentPlan{Files: []sdk.FileChange{{Path: "config.json", Body: []byte(`{"model":"fixture"}`)}}}, nil
		},
		sdk.MethodSessionConvert: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var request sdk.SessionRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			for index := range request.Files {
				request.Files[index].Format = request.To
				request.Files[index].Body = bytes.ToUpper(request.Files[index].Body)
			}
			return sdk.SessionResult{Files: request.Files}, nil
		},
	}
	required := sdk.RequiredMethods(manifest)
	for name := range handlers {
		if !slices.Contains(required, name) {
			delete(handlers, name)
		}
	}
	var inbounds []codec.Inbound
	if manifest.Contract.Has(sdk.InboundCodec) {
		inbounds = []codec.Inbound{fixtureCodec{}}
	}
	actions := map[string]sdk.Handler{}
	for _, action := range manifest.Actions {
		if action.ID == "fixture.input-size" && action.Effect == "read" &&
			(action.Component == "" || action.Component == sdk.PrimaryComponent) {
			actions[action.ID] = func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
				return map[string]int{"bytes": len(call.Params)}, nil
			}
		}
		if action.ID == "fixture.auth-read" && action.Effect == "read" &&
			(action.Component == "" || action.Component == sdk.PrimaryComponent) {
			actions[action.ID] = func(ctx context.Context, _ sdk.Call, stream *sdk.Stream) (any, error) {
				var result sdk.StateCASResult
				err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{
					Key: "auth.read-escape", Version: "0", Value: json.RawMessage(`true`),
				}, &result)
				return result, err
			}
		}
	}
	return sdk.Module{Manifest: manifest, Handlers: handlers, Inbounds: inbounds, Actions: actions}
}

func fixtureAuthContinuation(ctx context.Context, stream *sdk.Stream, before, after string) error {
	var current sdk.StateValue
	if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: "auth.continuation"}, &current); err != nil {
		return err
	}
	if string(current.Value) != strconv.Quote(before) {
		return errors.New("auth continuation is not current")
	}
	var result sdk.StateCASResult
	if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{
		Key: "auth.continuation", Version: current.Version, Value: json.RawMessage(strconv.Quote(after)),
	}, &result); err != nil {
		return err
	}
	if !result.Swapped {
		return errors.New("auth continuation was replaced")
	}
	return nil
}

func fixtureTool(ctx context.Context, call sdk.Call, stream *sdk.Stream) (any, error) {
	var request sdk.ToolRequest
	if err := json.Unmarshal(call.Params, &request); err != nil {
		return nil, err
	}
	var args struct {
		Action  string          `json:"action"`
		Key     string          `json:"key"`
		Version string          `json:"version"`
		Value   json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(request.Arguments, &args); err != nil {
		return nil, err
	}
	switch args.Action {
	case "request-policy":
		return fixtureRequestPolicy(ctx, call, stream, args.Value)
	case "request-policy-afterwait":
		return fixtureRequestPolicyAfterWait(ctx, call, stream, args.Value)
	case "catalog":
		var projection sdk.CatalogReadResult
		err := stream.HostCall(ctx, sdk.MethodCatalogRead, sdk.CatalogReadRequest{}, &projection)
		return projection, err
	case "diagnostic":
		var result sdk.DiagnosticResult
		if err := stream.HostCall(ctx, sdk.MethodDiagnosticEmit, args.Value, &result); err != nil {
			return nil, err
		}
		return result, nil
	case "usage-invalidate":
		if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
			return nil, err
		}
		var result sdk.UsageInvalidateResult
		if err := stream.HostCall(ctx, sdk.MethodUsageInvalidate, sdk.UsageInvalidateRequest{}, &result); err != nil {
			return nil, err
		}
		return result, nil
	case "stream":
		for _, text := range []string{"first", "second"} {
			if err := stream.Emit(ctx, "data", []byte(text)); err != nil {
				return nil, err
			}
		}
	case "wait":
		if err := stream.Emit(ctx, "ready", nil); err != nil {
			return nil, err
		}
		<-ctx.Done()
		return nil, ctx.Err()
	case "get":
		var value sdk.StateValue
		if err := stream.HostCall(ctx, sdk.MethodStateGet, sdk.StateGetRequest{Key: args.Key}, &value); err != nil {
			return nil, err
		}
		return value, nil
	case "cas":
		var value sdk.StateCASResult
		if err := stream.HostCall(ctx, sdk.MethodStateCAS, sdk.StateCASRequest{Key: args.Key, Version: args.Version, Value: args.Value}, &value); err != nil {
			return nil, err
		}
		return value, nil
	case "auth":
		return json.RawMessage(call.Auth), nil
	case "proxy":
		var value sdk.NetworkProxyResult
		if err := stream.HostCall(ctx, sdk.MethodNetworkProxy, sdk.NetworkProxyRequest{URL: args.Key}, &value); err != nil {
			return nil, err
		}
		return value, nil
	case "replace", "replace-unaccepted":
		if args.Action == "replace" {
			if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
				return nil, err
			}
		}
		var value sdk.AccountReplaceResult
		if err := stream.HostCall(ctx, sdk.MethodAccountReplace, sdk.AccountReplaceRequest{Credentials: args.Value}, &value); err != nil {
			return nil, err
		}
		return value, nil
	}
	return map[string]any{"pid": os.Getpid(), "scope": call.Scope}, nil
}

func TestWorkerHostServicesHonorProxyAndCredentialEpoch(t *testing.T) {
	manager, _ := fixtureManager(t)
	ctx := netproxy.With(context.Background(), "socks5://127.0.0.1:11111")
	result, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, sdk.Scope{},
		sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"proxy","key":"https://203.0.113.40/endpoint"}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var proxy sdk.NetworkProxyResult
	if json.Unmarshal(result, &proxy) != nil || proxy.URL != "socks5://127.0.0.1:11111" {
		t.Fatalf("scoped proxy: %s", result)
	}
	account, err := manager.Store().SaveAccount(Account{Plugin: "fixture", Provider: "provider", ID: "account", Auth: json.RawMessage(`{"token":"old"}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	scope := sdk.Scope{Provider: "provider", Account: account.ID, Generation: account.Generation}
	_, err = manager.Call(context.Background(), "fixture", sdk.MethodToolCall, scope,
		sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"replace-unaccepted","value":{"token":"must-not-save"}}`)}, nil)
	if err == nil {
		t.Fatal("unaccepted account replacement was granted")
	}
	current, err := manager.Store().GetAccount("fixture", "provider", "account")
	if err != nil || string(current.Auth) != `{"token":"old"}` {
		t.Fatalf("unaccepted replacement changed state: %+v %v", current, err)
	}
	result, err = manager.Call(context.Background(), "fixture", sdk.MethodToolCall, scope,
		sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"replace","value":{"token":"new"}}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var updated sdk.AccountReplaceResult
	if json.Unmarshal(result, &updated) != nil || updated.ID != "account" || updated.Generation != account.Generation+1 {
		t.Fatalf("replacement result: %s", result)
	}
	current, err = manager.Store().GetAccount("fixture", "provider", "account")
	if err != nil || current.Generation != updated.Generation || string(current.Auth) != `{"token":"new"}` {
		t.Fatalf("replacement was not durable: %+v %v", current, err)
	}
}

func TestWorkerHostStateRoundTripsBeyondStreamChunkSize(t *testing.T) {
	manager, _ := fixtureManager(t)
	value := strings.Repeat("state", 64<<10)
	arguments, _ := json.Marshal(map[string]any{"action": "cas", "key": "large", "value": value})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, sdk.Scope{},
		sdk.ToolRequest{ID: "tool", Arguments: arguments}, nil); err != nil {
		t.Fatal(err)
	}
	var result sdk.StateValue
	if err := manager.Invoke(ctx, "fixture", sdk.MethodToolCall, sdk.Scope{},
		sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"get","key":"large"}`)}, &result, nil); err != nil {
		t.Fatal(err)
	}
	var decoded string
	if !result.Found || json.Unmarshal(result.Value, &decoded) != nil || decoded != value {
		t.Fatalf("large scoped state: found=%v bytes=%d", result.Found, len(result.Value))
	}
}

type fixtureCodec struct{}

func (fixtureCodec) ID() string               { return "echo" }
func (fixtureCodec) Path() string             { return "/sdk-fixture/echo" }
func (fixtureCodec) Contract() codec.Contract { return codec.CatalogContract() }
func (fixtureCodec) Decode(_ context.Context, headers http.Header, body []byte) (codec.Request, error) {
	var request struct {
		Model   string `json:"model"`
		Prompt  string `json:"prompt"`
		Catalog bool   `json:"catalog"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return codec.Request{}, err
	}
	if headers.Get("Authorization") != "" {
		return codec.Request{}, errors.New("host authority reached the fixture")
	}
	if request.Catalog {
		return codec.Request{Protocol: codec.Models}, nil
	}
	canonical, _ := json.Marshal(map[string]any{"model": request.Model, "messages": []map[string]string{{"role": "user", "content": request.Prompt}}})
	return codec.Request{Protocol: codec.Chat, Body: canonical}, nil
}
func (fixtureCodec) Reply(writer http.ResponseWriter) codec.Response { return fixtureReply{writer} }

type fixtureReply struct{ http.ResponseWriter }

func (fixtureReply) Finish(error) error { return nil }

func fixturePackage(t *testing.T) string {
	t.Helper()
	return fixturePackageAt(t, 1)
}

func fixturePackageAt(t testing.TB, apiMinor int, excluded ...sdk.Capability) string {
	t.Helper()
	directory := t.TempDir()
	entry := "worker"
	if filepath.Ext(os.Args[0]) == ".exe" {
		entry += ".exe"
	}
	input, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile(filepath.Join(directory, entry), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(output, input); err != nil {
		t.Fatal(err)
	}
	if err = output.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := sdk.Manifest{
		Schema: 1, ID: "fixture", Version: "1.0.0", Runtime: "exec", Entry: entry, Args: []string{"--sdk-test-worker"},
		Contract: sdk.Contract{
			Version: sdk.APIVersion{Major: 1, Minor: apiMinor},
			Capabilities: []sdk.Capability{
				sdk.InboundCodec, sdk.OutboundExecutor, sdk.AgentWiring, sdk.AccountAuth,
				sdk.ModelDiscovery, sdk.UsageReporter, sdk.OperationControl,
				sdk.ToolProvider, sdk.SessionMigration, sdk.ModuleRPC,
			},
		},
		Inbounds:  []sdk.InboundDescriptor{{ID: "echo", Path: "/sdk-fixture/echo"}},
		Providers: []sdk.ProviderDescriptor{{ID: "provider", Name: "Fixture", Protocols: []codec.Protocol{codec.Chat}, Models: []sdk.Model{{ID: "model"}}}},
		Agents:    []sdk.AgentDescriptor{{ID: "agent", Name: "Fixture agent"}},
		Sessions:  []sdk.SessionDescriptor{{ID: "session", Name: "Fixture session"}},
		Tools:     []sdk.ToolDescriptor{{Name: "tool", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}
	manifest.Contract.Capabilities = slices.DeleteFunc(manifest.Contract.Capabilities, func(capability sdk.Capability) bool {
		return slices.Contains(excluded, capability)
	})
	b, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, sdk.ManifestFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return directory
}

func fixtureManager(t testing.TB) (*Manager, Installed) {
	t.Helper()
	return fixtureManagerAt(t, 1)
}

func fixtureManagerAt(t testing.TB, apiMinor int, excluded ...sdk.Capability) (*Manager, Installed) {
	t.Helper()
	manager := NewManager(t.TempDir())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	entry, err := manager.Install(ctx, fixturePackageAt(t, apiMinor, excluded...))
	if err != nil {
		t.Fatal(err)
	}
	return manager, entry
}

func toolCall(t *testing.T, manager *Manager, scope sdk.Scope, action string, event func(Event) error) json.RawMessage {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"action": action})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, scope, sdk.ToolRequest{ID: "tool", Arguments: b}, event)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWorkerInstalledAndMultiplexed(t *testing.T) {
	manager, _ := fixtureManager(t)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"stream"}`)}, func(event Event) error {
			if event.Name == "data" {
				select {
				case <-started:
				default:
					close(started)
					<-release
				}
			}
			return nil
		})
		done <- err
	}()
	<-started
	ping := toolCall(t, manager, sdk.Scope{}, "pid", nil)
	if !bytes.Contains(ping, []byte(`"pid"`)) {
		t.Fatal(string(ping))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProviderCancellationPreservesQueuedWorkerResult(t *testing.T) {
	worker := &workerClient{lifetime: t.Context(), readDone: make(chan struct{})}
	for _, test := range []struct{ name, code, outcome string }{
		{"uncertain", "fixture", "uncertain"},
		{"not-started", "fixture", "not-started"},
		{"inference handoff", sdk.InferenceHandoffCode, "uncertain"},
		{"interrupted inference handoff", sdk.InferenceInterruptedHandoffCode, "uncertain"},
	} {
		t.Run(test.name, func(t *testing.T) {
			independent := &sdk.Error{Code: test.code, Outcome: test.outcome}
			for _, eventAlreadyRead := range []bool{false, true} {
				pending := &pendingCall{frames: make(chan sdk.Frame, 2)}
				if !eventAlreadyRead {
					pending.frames <- sdk.Frame{Kind: "event", Event: "accepted"}
				}
				pending.frames <- sdk.Frame{Kind: "result", Error: independent}
				reply, err := worker.providerReplyOnCancel(pending, eventAlreadyRead)
				if test.outcome == "not-started" || test.code == sdk.InferenceHandoffCode || test.code == sdk.InferenceInterruptedHandoffCode {
					var fence *OutcomeError
					if !errors.As(err, &fence) || fence.Outcome != "uncertain" {
						t.Fatalf("unread event allowed replay: reply=%+v error=%v", reply, err)
					}
				} else if err != nil || reply.Error != independent {
					t.Fatalf("worker outcome was lost: reply=%+v error=%v", reply, err)
				}
			}
		})
	}
}

func TestProviderEventScopeCancellationWithQueuedResult(t *testing.T) {
	for _, outcome := range []string{"not-started", "uncertain"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			worker := &workerClient{
				lifetime: t.Context(), pending: make(map[string]*pendingCall),
				slots: make(chan struct{}, 1), regularSlots: make(chan struct{}, 1),
				writes: make(chan workerWrite), cancelFrames: make(chan sdk.Frame, 1),
			}
			done := make(chan error, 1)
			go func() {
				_, err := worker.call(ctx, sdk.MethodProviderExecute, sdk.Scope{}, nil, nil, func(Event) error {
					cancel()
					return errProviderEventScopeCanceled
				})
				done <- err
			}()
			// Queue both frames before letting the caller consume the event.
			work := <-worker.writes
			pending := worker.pending[work.frame.ID]
			workerErr := &sdk.Error{Code: "fixture", Outcome: outcome}
			pending.frames <- sdk.Frame{Kind: "event", Event: "accepted", Seq: 1}
			pending.frames <- sdk.Frame{Kind: "result", Error: workerErr}
			work.done <- nil
			err := <-done
			worker.cancelWG.Wait()
			if outcome == "uncertain" {
				if err != workerErr {
					t.Fatalf("queued worker failure = %v, want %v", err, workerErr)
				}
				return
			}
			var fence *OutcomeError
			if !errors.As(err, &fence) || fence.Outcome != "uncertain" || errors.Is(err, ErrProviderRequestCanceled) {
				t.Fatalf("not-started behind unvalidated acceptance = %v, want independent uncertain outcome", err)
			}
		})
	}
}

func TestWorkerWriteCancellationKeepsPublishedResult(t *testing.T) {
	request, cancel := context.WithCancel(t.Context())
	cancel()
	stopped, stop := context.WithCancel(t.Context())
	stop()
	writeFailure := errors.New("fixture writer failed")
	for _, test := range []struct {
		name     string
		lifetime context.Context
		kind     string
		result   error
	}{
		{"failed call", t.Context(), "call", writeFailure},
		{"completed call", t.Context(), "call", nil},
		{"failed acknowledgment after worker exit", stopped, "ack", writeFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			worker := &workerClient{lifetime: test.lifetime}
			for range 32 {
				work := newWorkerWrite(request, sdk.Frame{Kind: test.kind, Method: sdk.MethodProviderExecute})
				if work.writeClaimed != nil {
					work.writeClaimed.Store(true)
				}
				work.done <- test.result
				if err := worker.awaitWrite(request, work); err != test.result {
					t.Fatalf("write outcome = %v, want %v", err, test.result)
				}
			}
		})
	}
}

func TestWorkerCancellationKeepsNextIndependentCall(t *testing.T) {
	manager, _ := fixtureManager(t)
	first := toolCall(t, manager, sdk.Scope{}, "pid", nil)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := manager.Call(ctx, "fixture", sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"wait"}`)}, func(event Event) error {
			if event.Name == "ready" {
				close(started)
			}
			return nil
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel result: %v", err)
	}
	second := toolCall(t, manager, sdk.Scope{}, "pid", nil)
	var a, b struct {
		PID int `json:"pid"`
	}
	json.Unmarshal(first, &a)
	json.Unmarshal(second, &b)
	if a.PID != b.PID {
		t.Fatalf("cooperative cancellation restarted worker: %d -> %d", a.PID, b.PID)
	}
}

func TestCanceledWorkerCallDrainsItsInFlightHostFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	scope := sdk.Scope{Plugin: "fixture", Account: "bound", Generation: 1}
	pending := &pendingCall{ctx: t.Context(), scope: scope, canceled: true, cancelAt: time.Now()}
	client := &workerClient{
		lifetime: ctx,
		pending:  map[string]*pendingCall{"parent": pending},
		hostCall: func(context.Context, sdk.Scope, string, json.RawMessage) (any, error) {
			t.Error("a canceled call executed a host operation")
			return nil, nil
		},
	}
	t.Cleanup(func() {
		cancel()
		client.hostWG.Wait()
	})
	frame := sdk.Frame{
		Kind: "host.call", ID: "host/1", Parent: "parent", Method: sdk.MethodStateGet,
		Scope: scope, Params: json.RawMessage(`{"key":"fixture"}`),
	}
	foreign := frame
	foreign.Scope.Account = "foreign"
	if client.dispatchHost(foreign) {
		t.Fatal("cancellation admitted a foreign authority")
	}
	unowned := frame
	unowned.Parent = "unknown"
	if client.dispatchHost(unowned) {
		t.Fatal("cancellation admitted an unknown parent")
	}
	kept := client.dispatchHost(frame)
	cancel()
	client.hostWG.Wait()
	if !kept {
		t.Fatal("callback already in flight would retire the healthy worker")
	}
	pending.ended = true
	if client.dispatchHost(frame) {
		t.Fatal("a finished call accepted another host frame")
	}
}

func TestRefreshCancellationWhileWaitingForFirstWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, stop := context.WithCancel(t.Context())
		reader, writer := io.Pipe()
		client := &workerClient{
			stdin: writer, lifetime: lifetime, writes: make(chan workerWrite), writeDone: make(chan struct{}),
		}
		go client.writeLoop()
		defer func() {
			stop()
			reader.Close()
			writer.Close()
			<-client.writeDone
		}()

		first := make(chan error, 1)
		go func() { first <- client.send(lifetime, sdk.Frame{Kind: "ack", ID: "first"}) }()
		synctest.Wait()

		caller, cancelCaller := context.WithCancel(lifetime)
		defer cancelCaller()
		refresh := make(chan error, 1)
		go func() {
			refresh <- client.sendPrepared(caller, sdk.Frame{Kind: "call", ID: "refresh", Method: sdk.MethodAuthRefresh},
				&workerCallPreparation{
					admit: func(_ context.Context, commit func() error) error { return commit() },
					begin: func(ctx context.Context) error { return ctx.Err() },
				})
		}()
		synctest.Wait()
		cancelCaller()

		frames := json.NewDecoder(reader)
		var frame sdk.Frame
		if err := frames.Decode(&frame); err != nil || frame.ID != "first" {
			t.Fatalf("prior frame: %+v, %v", frame, err)
		}
		if err := <-first; err != nil {
			t.Fatal(err)
		}

		last := make(chan error, 1)
		go func() { last <- client.send(lifetime, sdk.Frame{Kind: "ack", ID: "last"}) }()
		if err := frames.Decode(&frame); err != nil || frame.ID != "last" {
			t.Fatalf("canceled refresh wrote a frame: %+v, %v", frame, err)
		}
		var outcome *OutcomeError
		if err := <-refresh; !errors.As(err, &outcome) || outcome.Outcome != "not-started" || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled refresh outcome: %v", err)
		}
		if err := <-last; err != nil {
			t.Fatal(err)
		}
	})
}

func TestRefreshWriterReservationRepeatsAdmissionAfterInterveningFrame(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		name := "unchanged policy"
		if revoke {
			name = "changed policy"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lifetime, stop := context.WithCancel(t.Context())
				reader, writer := io.Pipe()
				client := &workerClient{
					stdin: writer, lifetime: lifetime, writes: make(chan workerWrite), writeDone: make(chan struct{}),
				}
				go client.writeLoop()
				defer func() {
					stop()
					reader.Close()
					writer.Close()
					<-client.writeDone
				}()
				checks := 0
				firstChecked, finishCheck := make(chan struct{}), make(chan struct{})
				policyChanged := errors.New("synthetic policy changed")
				var denied bool
				refresh := make(chan error, 1)
				go func() {
					refresh <- client.sendPrepared(lifetime, sdk.Frame{Kind: "call", ID: "refresh", Method: sdk.MethodAuthRefresh},
						&workerCallPreparation{
							admit: func(_ context.Context, commit func() error) error {
								checks++
								if denied {
									return policyChanged
								}
								if checks == 1 {
									close(firstChecked)
									<-finishCheck
								}
								return commit()
							},
							begin: func(ctx context.Context) error { return ctx.Err() },
						})
				}()
				<-firstChecked
				ack := make(chan error, 1)
				go func() { ack <- client.send(lifetime, sdk.Frame{Kind: "ack", ID: "intervening"}) }()
				frames := json.NewDecoder(reader)
				var frame sdk.Frame
				if err := frames.Decode(&frame); err != nil || frame.ID != "intervening" {
					t.Errorf("ordinary frame could not pass during admission: %+v, %v", frame, err)
				}
				if err := <-ack; err != nil {
					t.Error(err)
				}
				denied = revoke
				close(finishCheck)

				if !revoke {
					if err := frames.Decode(&frame); err != nil || frame.ID != "refresh" {
						t.Errorf("re-admitted frame: %+v, %v", frame, err)
					}
				}
				err := <-refresh
				if revoke {
					var outcome *OutcomeError
					if !errors.As(err, &outcome) || outcome.Outcome != "not-started" || !errors.Is(err, policyChanged) {
						t.Errorf("intervening policy change sent a stale frame: %v", err)
					}
				} else if err != nil {
					t.Error(err)
				}
				if checks != 2 {
					t.Errorf("candidate was checked %d times, want 2", checks)
				}
			})
		})
	}
}

func TestCanceledOrdinaryWriteBehindCommittedRefreshKeepsWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, stop := context.WithCancel(t.Context())
		reader, writer := io.Pipe()
		client := &workerClient{
			stdin: writer, stdout: reader, lifetime: lifetime, cancel: stop,
			writes: make(chan workerWrite), writeDone: make(chan struct{}),
		}
		go client.writeLoop()
		defer func() {
			stop()
			reader.Close()
			writer.Close()
			<-client.writeDone
		}()
		enter, release := make(chan struct{}), make(chan struct{})
		refresh := make(chan error, 1)
		go func() {
			refresh <- client.sendPrepared(lifetime, sdk.Frame{Kind: "call", ID: "refresh", Method: sdk.MethodAuthRefresh},
				&workerCallPreparation{
					admit: func(_ context.Context, commit func() error) error { return commit() },
					begin: func(ctx context.Context) error {
						close(enter)
						<-release
						return ctx.Err()
					},
				})
		}()
		<-enter
		ordinary, cancelOrdinary := context.WithCancel(lifetime)
		defer cancelOrdinary()
		work := newWorkerWrite(ordinary, sdk.Frame{Kind: "call", ID: "canceled"})
		client.writes <- work
		canceled := make(chan error, 1)
		go func() { canceled <- client.awaitWrite(ordinary, work) }()
		close(release)
		synctest.Wait()
		cancelOrdinary()
		var outcome *OutcomeError
		err := <-canceled
		if !errors.As(err, &outcome) || outcome.Outcome != "not-started" || !errors.Is(err, context.Canceled) {
			t.Fatalf("unwritten ordinary frame reported %v", err)
		}

		frames := json.NewDecoder(reader)
		var frame sdk.Frame
		if err := frames.Decode(&frame); err != nil || frame.ID != "refresh" {
			t.Fatalf("committed refresh was interrupted: %+v, %v", frame, err)
		}
		if err := <-refresh; err != nil {
			t.Fatal(err)
		}
		ack := make(chan error, 1)
		go func() { ack <- client.send(lifetime, sdk.Frame{Kind: "ack", ID: "after"}) }()
		if err := frames.Decode(&frame); err != nil || frame.ID != "after" {
			t.Fatalf("canceled ordinary frame was written or worker was closed: %+v, %v", frame, err)
		}
		if err := <-ack; err != nil {
			t.Fatal(err)
		}
	})
}

func TestWorkerAcceptanceDurableAndCrashNeverReplayed(t *testing.T) {
	manager, _ := fixtureManager(t)
	account, err := manager.Store().SaveAccount(Account{Plugin: "fixture", Provider: "provider", ID: "account", Auth: json.RawMessage(`{"token":"selected"}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	scope := sdk.Scope{Provider: "provider", Account: account.ID, Generation: account.Generation, Operation: "crash-operation", Attempt: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	accepted := false
	_, err = manager.Call(ctx, "fixture", sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{Protocol: "chat", Model: "crash"}, func(event Event) error {
		if event.Name == "accepted" {
			record, err := manager.Store().Operation("fixture", scope.Operation)
			if err != nil || record.State != "accepted" {
				return fmt.Errorf("not durable before acknowledgement: %+v %v", record, err)
			}
			accepted = true
		}
		return nil
	})
	var outcome *OutcomeError
	if !accepted || !errors.As(err, &outcome) || outcome.Outcome != "uncertain" {
		t.Fatalf("crash: accepted=%v err=%v", accepted, err)
	}
	record, err := manager.Store().Operation("fixture", scope.Operation)
	if err != nil || record.State != "uncertain" {
		t.Fatalf("journal after crash: %+v %v", record, err)
	}
	_, err = manager.Call(ctx, "fixture", sdk.MethodProviderExecute, scope, sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, nil)
	if err == nil {
		t.Fatal("a previous operation was replayed")
	}
	toolCall(t, manager, sdk.Scope{}, "pid", nil)
}

func TestWorkerProviderStreamRechecksSelectedAccount(t *testing.T) {
	for _, change := range []string{"replacement", "sign out"} {
		t.Run(change, func(t *testing.T) {
			manager, installed := fixtureManager(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			account, err := manager.Store().SaveAccount(Account{
				Plugin: installed.Manifest.ID, Provider: "provider", ID: "account", Auth: json.RawMessage(`{"token":"selected"}`),
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			scope := sdk.Scope{Plugin: account.Plugin, Provider: account.Provider, Account: account.ID,
				Generation: account.Generation, Operation: "revoked-stream", Attempt: 1}
			var events []string
			wantCode := "stale_generation"
			if change == "sign out" {
				wantCode = "not_found"
			}
			_, err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope,
				sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, func(event Event) error {
					events = append(events, event.Name)
					if event.Name != "accepted" {
						return nil
					}
					if change == "sign out" {
						return manager.DeleteSubscriptionAccount(ctx, scope, "")
					}
					account.Auth = json.RawMessage(`{"token":"replacement"}`)
					_, err := NewStore(manager.Namespace()).SaveAccount(account, scope.Generation)
					return err
				})
			storeTestError(t, err, wantCode)
			var outcome *OutcomeError
			if !errors.As(err, &outcome) || outcome.Outcome != "uncertain" || !slices.Equal(events, []string{"accepted"}) {
				t.Fatalf("revoked stream delivered events %v with outcome %v", events, err)
			}
			journal, err := manager.Store().Operation(scope.Plugin, scope.Operation)
			if err != nil || journal.State != "uncertain" || journal.Scope != scope {
				t.Fatalf("revoked stream lost its durable operation: %+v %v", journal, err)
			}
		})
	}
}

func BenchmarkWorkerProviderStreamSelectedAccount(bench *testing.B) {
	manager, installed := fixtureManager(bench)
	account, err := manager.Store().SaveAccount(Account{
		Plugin: installed.Manifest.ID, Provider: "provider", ID: "account",
		Auth: json.RawMessage(`{"token":"` + strings.Repeat("a", 48<<10) + `"}`),
	}, 0)
	if err != nil {
		bench.Fatal(err)
	}
	scope := sdk.Scope{Plugin: account.Plugin, Provider: account.Provider, Account: account.ID, Generation: account.Generation}
	request := sdk.ExecuteRequest{Protocol: "chat", Model: "model"}
	call := func() {
		var events int
		if _, err := manager.Call(bench.Context(), scope.Plugin, sdk.MethodProviderExecute, scope, request, func(event Event) error {
			events++
			return nil
		}); err != nil || events != 3 {
			bench.Fatalf("provider stream delivered %d events: %v", events, err)
		}
	}
	call()
	bench.ReportAllocs()
	for bench.Loop() {
		call()
	}
}

func TestWorkerScopedHostStateAndGeneration(t *testing.T) {
	manager, _ := fixtureManager(t)
	account, err := manager.Store().SaveAccount(Account{Plugin: "fixture", Provider: "provider", ID: "account", Auth: json.RawMessage(`{"secret":"only-selected"}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	scope := sdk.Scope{Provider: "provider", Account: account.ID, Generation: account.Generation}
	out, err := manager.Call(context.Background(), "fixture", sdk.MethodToolCall, scope, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"cas","key":"value","value":{"x":1}}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var swapped sdk.StateCASResult
	if json.Unmarshal(out, &swapped) != nil || !swapped.Swapped || swapped.Version != "1" {
		t.Fatalf("CAS: %s", out)
	}
	global := toolCall(t, manager, sdk.Scope{}, "auth", nil)
	if string(global) != "null" {
		t.Fatalf("unselected account exposed: %s", global)
	}
	auth := toolCall(t, manager, scope, "auth", nil)
	if string(auth) != `{"secret":"only-selected"}` {
		t.Fatalf("selected auth: %s", auth)
	}
	if _, err = manager.Store().SaveAccount(Account{Plugin: "fixture", Provider: "provider", ID: "account", Auth: json.RawMessage(`{"secret":"rotated"}`)}, account.Generation); err != nil {
		t.Fatal(err)
	}
	_, err = manager.Call(context.Background(), "fixture", sdk.MethodToolCall, scope, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, nil)
	if err == nil {
		t.Fatal("revoked account generation was accepted")
	}
}

func TestWorkerLeaseSurvivesUpgradeAndBlocksDisabledCalls(t *testing.T) {
	manager, entry := fixtureManager(t)
	lease, err := manager.Acquire(context.Background(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err = manager.SetEnabled(context.Background(), "fixture", false); err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Call(context.Background(), "fixture", sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, nil); err == nil {
		t.Fatal("disabled module accepted new work")
	}
	result, err := lease.Call(context.Background(), sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, nil)
	if err != nil || !bytes.Contains(result, []byte(`"pid"`)) {
		t.Fatalf("leased generation failed: %s %v", result, err)
	}
	if lease.Revision() != entry.Revision {
		t.Fatal("lease changed generation")
	}
}

func TestWorkerConcurrentCallsHaveDistinctOperations(t *testing.T) {
	manager, _ := fixtureManager(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := manager.Call(context.Background(), "fixture", sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkerReservesResponseAndControlCredit(t *testing.T) {
	manager, _ := fixtureManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	registry, err := manager.Protocols()
	if err != nil {
		t.Fatal(err)
	}
	inbound, _ := registry.Lookup("/sdk-fixture/echo")
	inbound = codec.Bind(inbound, ctx)
	recorder := httptest.NewRecorder()
	reply := inbound.Reply(recorder)
	defer reply.Finish(nil)
	if _, err := inbound.Decode(ctx, http.Header{}, []byte(`{"model":"fixture/model","prompt":"test"}`)); err != nil {
		t.Fatal(err)
	}
	lease, err := manager.Acquire(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	count := cap(lease.client.regularSlots)
	waiting := make(chan struct{}, count)
	done := make(chan error, count)
	waits, cancelWaits := context.WithCancel(ctx)
	defer cancelWaits()
	for range count {
		go func() {
			_, err := manager.Call(waits, "fixture", sdk.MethodToolCall, sdk.Scope{},
				sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"wait"}`)},
				func(event Event) error {
					if event.Name == "ready" {
						waiting <- struct{}{}
					}
					return nil
				})
			done <- err
		}()
	}
	for range count {
		select {
		case <-waiting:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	reply.WriteHeader(200)
	if _, err := reply.Write([]byte("still moving")); err != nil {
		t.Fatal("native response was blocked behind inference:", err)
	}
	var control sdk.OperationResult
	if err := manager.Invoke(ctx, "fixture", sdk.MethodOperationStatus, sdk.Scope{}, sdk.OperationRequest{OperationID: "inspect"}, &control, nil); err != nil {
		t.Fatal("operation control was blocked behind inference:", err)
	}
	cancelWaits()
	for range count {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if recorder.Body.String() != "still moving" {
		t.Fatal(recorder.Body.String())
	}
}

func TestWorkerPackageTamperingIsRefused(t *testing.T) {
	manager, entry := fixtureManager(t)
	if err := os.WriteFile(filepath.Join(manager.root, entry.Directory, sdk.ManifestFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := manager.Call(context.Background(), "fixture", sdk.MethodToolCall, sdk.Scope{}, sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, nil)
	if err == nil {
		t.Fatal("tampered package started")
	}
}

func TestWorkerRemovedAuthCapabilityDoesNotReceiveRetainedCredentials(t *testing.T) {
	manager, _ := fixtureManager(t)
	account, err := manager.Store().SaveAccount(Account{Plugin: "fixture", Provider: "provider", ID: "account",
		Auth: json.RawMessage(`{"secret":"retained"}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	source := fixturePackage(t)
	path := filepath.Join(source, sdk.ManifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Version = "1.0.1"
	manifest.Contract.Capabilities = slices.DeleteFunc(manifest.Contract.Capabilities, func(capability sdk.Capability) bool { return capability == sdk.AccountAuth })
	data, _ = json.Marshal(manifest)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Install(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	_, err = manager.Call(context.Background(), "fixture", sdk.MethodToolCall,
		sdk.Scope{Provider: "provider", Account: account.ID, Generation: account.Generation},
		sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"auth"}`)}, nil)
	if err == nil {
		t.Fatal("a removed account capability still granted credentials")
	}
	if auth := toolCall(t, manager, sdk.Scope{}, "auth", nil); string(auth) != "null" {
		t.Fatalf("credentials leaked to an unbound call: %s", auth)
	}
}

func TestManagerCallRefusesInvalidContractAndRevokedScopeBeforeStart(t *testing.T) {
	for _, test := range []struct {
		name   string
		method string
		scope  sdk.Scope
	}{
		{"outside contract", sdk.MethodLedgerObserve, sdk.Scope{}},
		{"undeclared provider", sdk.MethodToolCall, sdk.Scope{Provider: "unknown"}},
		{"revoked account", sdk.MethodToolCall, sdk.Scope{Provider: "provider", Account: "gone", Generation: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner, installed := fixtureManager(t)
			manager := NewManager(owner.Namespace())
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := manager.Close(ctx); err != nil {
					t.Error(err)
				}
			})
			if _, err := manager.Call(t.Context(), installed.Manifest.ID, test.method, test.scope,
				sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{"action":"auth"}`)}, nil); err == nil {
				t.Fatal("invalid call was accepted")
			}
			if manager.Running(installed.Manifest.ID) {
				t.Fatal("invalid call started an installed worker")
			}
			if auth := toolCall(t, manager, sdk.Scope{}, "auth", nil); string(auth) != "null" {
				t.Fatalf("ordinary invocation failed after rejected request: %s", auth)
			}
		})
	}
}

func TestManagerCallRechecksProviderExecutionAfterSlotWait(t *testing.T) {
	for _, scenario := range []struct {
		change  string
		minor   int
		inbound string
	}{
		{change: "configuration", minor: 9}, {change: "inbound enable epoch", minor: 9},
		{change: "account", minor: 9}, {change: "removed account", minor: 9}, {change: "privacy", minor: 9},
		{change: "account", minor: 8}, {change: "removed account", minor: 8}, {change: "privacy", minor: 8},
		{change: "account", minor: 8, inbound: "decoded"}, {change: "privacy", minor: 8, inbound: "decoded"},
		{change: "same CAS configuration", minor: 8}, {change: "same CAS public configuration", minor: 8},
		{change: "same CAS configuration", minor: 8, inbound: "synthetic"},
		{change: "same CAS configuration", minor: 8, inbound: "failed decode"},
		{change: "reordered configuration", minor: 8}, {change: "no configuration contract", minor: 0},
	} {
		name := scenario.change
		if scenario.minor < 9 {
			name = "legacy " + name
		}
		if scenario.inbound != "" {
			name = scenario.inbound + " inbound " + name
		}
		t.Run(name, func(t *testing.T) {
			var excluded []sdk.Capability
			if scenario.change == "same CAS public configuration" {
				excluded = append(excluded, sdk.AccountAuth, sdk.ModelDiscovery, sdk.UsageReporter)
			}
			if scenario.minor == 0 {
				excluded = append(excluded, sdk.ModuleRPC)
			}
			manager, installed := fixtureManagerAt(t, scenario.minor, excluded...)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			id := installed.Manifest.ID
			switch scenario.change {
			case "same CAS configuration", "same CAS public configuration", "reordered configuration":
				if _, err := manager.CompareAndSwapModuleConfig(ctx, id, "0", json.RawMessage(`{"mode":"fast","limit":1}`)); err != nil {
					t.Fatal(err)
				}
			}
			var lease *Lease
			decodeFails := scenario.inbound == "failed decode"
			bindsCodec := scenario.inbound == "decoded" || decodeFails
			if bindsCodec {
				ctx = WithInboundLease(ctx)
				registry, err := manager.ProtocolsContext(ctx)
				if err != nil {
					t.Fatal(err)
				}
				adapter, found := registry.Lookup(installed.Manifest.Inbounds[0].Path)
				if !found {
					t.Fatal("missing inbound codec")
				}
				call := codec.Bind(adapter, ctx)
				defer call.Reply(httptest.NewRecorder()).Finish(nil)
				body := []byte(`{"model":"fixture/model","prompt":"test"}`)
				if decodeFails {
					body = []byte(`invalid JSON`)
				}
				if _, err := call.Decode(ctx, nil, body); (err != nil) != decodeFails {
					t.Fatalf("decode returned %v, want error: %t", err, decodeFails)
				}
				lease = inboundLeaseFrom(ctx)
				if lease == nil || !lease.native {
					t.Fatal("decode did not pin a native lease")
				}
			} else {
				acquire := manager.Acquire
				if scenario.inbound == "synthetic" {
					acquire = manager.AcquireNative
				}
				selected, err := acquire(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				lease = selected
			}
			defer lease.Close()
			peer := NewManager(manager.Namespace())
			t.Cleanup(func() {
				if err := peer.Close(context.Background()); err != nil {
					t.Error(err)
				}
			})
			account, err := manager.Store().SaveAccount(Account{
				Plugin: id, Provider: "provider", ID: "account", Auth: json.RawMessage(`{"token":"original"}`),
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			scope := sdk.Scope{Plugin: id, Provider: account.Provider, Account: account.ID, Generation: account.Generation,
				Operation: "waiting-execute", Attempt: 1}
			if scenario.change == "same CAS public configuration" {
				scope.Account, scope.Generation = "", 0
			}
			request := sdk.ExecuteRequest{Protocol: "chat", Model: "model"}
			if scenario.minor >= 9 {
				ctx = WithProviderExecuteSelection(ctx, lease.Revision(), lease.ConfigVersion(), lease.worker.entry.EnableGeneration)
			}
			if !bindsCodec && (scenario.change == "inbound enable epoch" || scenario.minor < 9) {
				ctx = WithInboundLease(ctx)
				pinInboundLease(ctx, lease)
			}
			bound := make(chan ProviderExecutionBinding, 1)
			ctx = WithProviderExecutionBinding(ctx, func(actual ProviderExecutionBinding) { bound <- actual })
			slots := lease.client.regularSlots
			for range cap(slots) {
				slots <- struct{}{}
			}
			release := sync.OnceFunc(func() {
				for range cap(slots) {
					<-slots
				}
			})
			result := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, err := manager.Call(ctx, id, sdk.MethodProviderExecute, scope, request, nil)
				result <- err
			}()
			defer func() {
				cancel()
				release()
				<-done
			}()
			select {
			case actual := <-bound:
				if actual.Scope != scope || actual.PackageRevision != lease.Revision() || actual.ConfigVersion != lease.ConfigVersion() ||
					actual.EnableGeneration != lease.worker.entry.EnableGeneration {
					t.Fatalf("execution bound another selection: %+v", actual)
				}
			case err := <-result:
				t.Fatalf("execute returned before the slot opened: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if scenario.inbound == "decoded" {
				if _, err := peer.CompareAndSwapModuleConfig(ctx, id, lease.ConfigVersion(), json.RawMessage(`{"updated":true}`)); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario.change {
			case "configuration":
				_, err = peer.CompareAndSwapModuleConfig(ctx, id, lease.ConfigVersion(), json.RawMessage(`{"updated":true}`))
			case "same CAS configuration", "same CAS public configuration":
				replaceRuntimeConfigAtSameVersion(t, peer, id, `"mode":"fast"`, `"mode":"safe"`)
			case "reordered configuration":
				replaceRuntimeConfigAtSameVersion(t, peer, id, `"mode":"fast","limit":1`, `"limit":1,"mode":"fast"`)
			case "no configuration contract":
				_, err = peer.Store().StateCASContext(ctx, sdk.Scope{Plugin: id}, moduleConfigKey, 0, json.RawMessage(`{"unused":true}`))
			case "inbound enable epoch":
				if err = peer.catalog.SetEnabled(ctx, id, false); err == nil {
					err = peer.catalog.SetEnabled(ctx, id, true)
				}
			case "account":
				account.Auth = json.RawMessage(`{"token":"replacement"}`)
				_, err = peer.Store().SaveAccount(account, account.Generation)
			case "removed account":
				err = peer.Store().DeleteAccount(id, account.Provider, account.ID, account.Generation)
			case "privacy":
				t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
			}
			if err != nil {
				t.Fatal(err)
			}
			next := lease.client.next.Load()
			release()
			err = <-result
			if scenario.change == "reordered configuration" || scenario.change == "no configuration contract" {
				if err != nil || lease.client.next.Load() == next {
					t.Fatalf("compatible selection did not reach RPC admission: %v", err)
				}
				return
			}
			var outcome *OutcomeError
			if !errors.As(err, &outcome) || outcome.Outcome != "not-started" || lease.client.next.Load() != next {
				t.Fatalf("revoked selection crossed RPC admission: %v", err)
			}
			wantCode := map[string]string{"account": "stale_generation", "removed account": "not_found", "privacy": "account_discovery_off"}[scenario.change]
			if wantCode != "" {
				var revoked *sdk.Error
				if !errors.As(err, &revoked) || revoked.Code != wantCode {
					t.Fatalf("account revocation lost its SDK error: %v", err)
				}
			}
			record, err := manager.Store().Operation(id, scope.Operation)
			if err != nil || record.State != "not-started" {
				t.Fatalf("pre-dispatch refusal left an incorrect journal: %+v %v", record, err)
			}
		})
	}
}

func TestManagerCallRechecksProviderExecutionAfterOwnerAdmission(t *testing.T) {
	for _, change := range []string{"enable epoch", "sign out", "privacy", "configuration replacement", "lease closing", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			t.Setenv("MAGPIE_NO_ACCOUNTS", "0")
			manager, scope := usageManagerVersion(t, 9, func(manifest *sdk.Manifest) {
				manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.ProviderSignIn, sdk.ProviderSavedSignIn)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if change == "configuration replacement" {
				if _, err := manager.CompareAndSwapModuleConfig(ctx, scope.Plugin, "0", json.RawMessage(`{"mode":"fast"}`)); err != nil {
					t.Fatal(err)
				}
			}
			lease, err := manager.Acquire(ctx, scope.Plugin)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()
			scope.Operation, scope.Attempt = "admitted-execute", 1
			ctx = WithProviderExecuteSelection(ctx, lease.Revision(), lease.ConfigVersion(), lease.worker.entry.EnableGeneration)
			logoutCtx := ctx
			checks := 0
			ctx = context.WithValue(ctx, windowAdmissionKey{}, func(ctx context.Context) error {
				checks++
				if checks != 2 {
					return nil
				}
				switch change {
				case "enable epoch":
					peer := NewCatalog(manager.Namespace())
					if err := peer.SetEnabled(ctx, scope.Plugin, false); err != nil {
						return err
					}
					return peer.SetEnabled(ctx, scope.Plugin, true)
				case "sign out":
					peer := NewManager(manager.Namespace())
					defer peer.Close(logoutCtx)
					logout := sdk.Scope{Plugin: scope.Plugin, Provider: scope.Provider, Account: scope.Account, Generation: scope.Generation}
					if _, err := peer.Call(logoutCtx, scope.Plugin, sdk.MethodAuthLogout, logout, sdk.AuthLogoutRequest{}, nil); err != nil {
						return err
					}
					return peer.DeleteSubscriptionAccount(logoutCtx, logout, "")
				case "privacy":
					t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
				case "configuration replacement":
					replaceRuntimeConfigAtSameVersion(t, manager, scope.Plugin, `"fast"`, `"safe"`)
				}
				return nil
			})
			if change == "lease closing" {
				ctx = WithInboundLease(ctx)
				pinInboundLease(ctx, lease)
				ctx = WithProviderExecutePolicy(ctx, func(context.Context) error {
					lease.closed.Store(true)
					return nil
				})
			}
			next := lease.client.next.Load()
			_, err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope,
				sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, nil)
			state := "not-started"
			if change == "unchanged" {
				state = "completed"
				if err != nil || lease.client.next.Load() == next {
					t.Fatalf("unchanged selection was not dispatched: %v", err)
				}
			} else {
				var outcome *OutcomeError
				if !errors.As(err, &outcome) || outcome.Outcome != "not-started" || lease.client.next.Load() != next {
					t.Fatalf("selection changed during owner admission crossed RPC dispatch: %v", err)
				}
				if change == "lease closing" && !errors.Is(err, context.Canceled) {
					t.Fatalf("closing lease lost its cancellation: %v", err)
				}
				if change == "sign out" {
					var refusal *sdk.Error
					if !errors.As(err, &refusal) || refusal.Code != "not_found" {
						t.Fatalf("sign-out lost its account refusal: %v", err)
					}
				}
				root, openErr := manager.catalog.open(false)
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer root.Close()
				held, lockErr := lockSubscriptionUse(ctx, root, scope.Plugin, scope.Provider, false)
				if lockErr != nil {
					t.Fatalf("refused execution retained subscription admission: %v", lockErr)
				}
				held()
			}
			if checks < 2 {
				t.Fatal("fixture did not reach subscription admission")
			}
			record, err := manager.Store().Operation(scope.Plugin, scope.Operation)
			if err != nil || record.State != state {
				t.Fatalf("execution journal: %+v, %v, want %q", record, err, state)
			}
		})
	}
}

func TestManagerCallProviderPrivacyPrecedesAccountRead(t *testing.T) {
	manager, scope := usageManagerVersion(t, 9)
	lease, err := manager.Acquire(t.Context(), scope.Plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	lock, err := os.OpenFile(filepath.Join(manager.Namespace(), "private", ".lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if held, err := filelock.TryLock(lock); err != nil || !held {
		t.Fatalf("hold account store: %t, %v", held, err)
	}
	defer filelock.Unlock(lock)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "1")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx = WithInboundLease(WithProviderExecuteSelection(ctx, lease.Revision(), lease.ConfigVersion(), lease.worker.entry.EnableGeneration))
	pinInboundLease(ctx, lease)
	_, err = manager.Call(ctx, scope.Plugin, sdk.MethodProviderExecute, scope,
		sdk.ExecuteRequest{Protocol: "chat", Model: "model"}, nil)
	var refusal *sdk.Error
	if !errors.As(err, &refusal) || refusal.Code != "account_discovery_off" {
		t.Fatalf("provider privacy did not refuse before waiting for the account store: %v", err)
	}
}

func TestDefaultNamespaceIsStableBeforeConfigExists(t *testing.T) {
	base := t.TempDir()
	actual := filepath.Join(base, "actual")
	if err := os.Mkdir(actual, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(actual, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	missing := filepath.Join(alias, "new", "config")
	before := canonicalConfigPath(missing)
	if err := os.MkdirAll(missing, 0o700); err != nil {
		t.Fatal(err)
	}
	after := canonicalConfigPath(missing)
	if before != after {
		t.Fatalf("creating configuration changed the worker namespace: %q -> %q", before, after)
	}
}

func TestMetadataManagerCanLeaveSynctestBubble(t *testing.T) {
	var manager *Manager
	synctest.Test(t, func(t *testing.T) {
		manager = NewManager(t.TempDir())
		if _, err := manager.List(); err != nil {
			t.Fatal(err)
		}
	})
	if err := manager.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestManagerCloseCancelsUnpublishedInstallationWorker(t *testing.T) {
	manager := NewManager(t.TempDir())
	source := fixturePackage(t)
	manifestPath := filepath.Join(source, sdk.ManifestFile)
	body, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest sdk.Manifest
	if err = json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "started")
	manifest.Args = []string{"--sdk-stall-handshake", marker}
	body, _ = json.Marshal(manifest)
	if err = os.WriteFile(manifestPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := manager.Install(ctx, source); done <- err }()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("installation worker did not start:", ctx.Err())
		}
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := manager.Close(closeCtx); err != nil {
		t.Fatal("manager shutdown did not own its installation worker:", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("interrupted installation was published")
		}
	case <-ctx.Done():
		t.Fatal("installation outlived manager close")
	}
	entries, err := manager.List()
	if err != nil || len(entries) != 0 {
		t.Fatalf("shutdown published an unfinished installation: %+v %v", entries, err)
	}
}

func TestWorkerCancellationDoesNotWaitForWedgedStdin(t *testing.T) {
	manager := NewManager(t.TempDir())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = manager.Close(ctx)
	})
	source := fixturePackage(t)
	path := filepath.Join(source, sdk.ManifestFile)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest sdk.Manifest
	if err = json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Contract.Version.Major != 1 || manifest.Contract.Version.Minor < 1 {
		t.Fatal("wedged stdin regression must exercise the SDK 1.1 component handshake")
	}
	manifest.Args = []string{"--sdk-wedged-input"}
	body, _ = json.Marshal(manifest)
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = manager.Install(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	lease, err := manager.Acquire(context.Background(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	ready := make(chan struct{})
	var configuration sdk.ComponentReadyResult
	var configurationErr error
	done := make(chan error, 1)
	callCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, err := manager.Call(callCtx, "fixture", sdk.MethodToolCall, sdk.Scope{},
			sdk.ToolRequest{ID: "tool", Arguments: json.RawMessage(`{}`)}, func(event Event) error {
				if event.Name == "ready" {
					configurationErr = json.Unmarshal(event.Data, &configuration)
					close(ready)
				}
				return nil
			})
		done <- err
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("wedged fixture did not start")
	}
	if configurationErr != nil || configuration.Component != sdk.PrimaryComponent || configuration.Instance == "" ||
		configuration.ConfigVersion != lease.ConfigVersion() {
		t.Fatalf("fixture wedged before completing its SDK 1.1 configuration: %+v, %v", configuration, configurationErr)
	}
	large := json.RawMessage(`"` + strings.Repeat("x", 8<<20) + `"`)
	written := make(chan error, 1)
	select {
	case lease.client.writes <- workerWrite{frame: sdk.Frame{Kind: "call", ID: "blocked-write", Method: sdk.MethodToolCall, Params: large}, done: written}:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture stdin did not accept the blocking write")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		select {
		case <-lease.client.readDone:
			t.Fatal("cancellation returned only after killing the worker")
		default:
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation blocked behind stdin")
	}
	select {
	case <-lease.client.done:
	case <-time.After(5 * time.Second):
		t.Fatal("unresponsive canceled worker was not retired")
	}
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writer outlived its worker")
	}
}
