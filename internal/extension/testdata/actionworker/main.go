// A schema owned by the fixture module, never interpreted by the host.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	sdk "github.com/yetone/magpie/pkg/extension"
)

type snapshot struct {
	Path       string `json:"path"`
	Body       []byte `json:"body"`
	BeforeHash string `json:"beforeHash"`
	Exists     bool   `json:"exists"`
}

type options struct {
	PortalEndpoint string                  `json:"portalEndpoint"`
	PortalKey      string                  `json:"portalKey"`
	OwnedFiles     []sdk.ActionSettingFile `json:"ownedFiles"`
	Gateway        string                  `json:"gateway"`
	Key            string                  `json:"key"`
	Field          string                  `json:"field"`
	Value          string                  `json:"value"`
	Previous       []sdk.ActionSettingFile `json:"previous"`
}

func settings(raw json.RawMessage) (snapshot, map[string]string, error) {
	var files struct {
		Files []snapshot `json:"files"`
	}
	if err := json.Unmarshal(raw, &files); err != nil || len(files.Files) == 0 {
		return snapshot{}, nil, fmt.Errorf("missing host snapshots")
	}
	file := files.Files[0]
	values := map[string]string{}
	if file.Exists {
		if err := json.Unmarshal(file.Body, &values); err != nil {
			return file, nil, err
		}
	}
	return file, values, nil
}

func main() {
	raw, err := os.ReadFile(sdk.ManifestFile)
	if err != nil {
		panic(err)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		panic(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "--portal-service" {
		if err := servePortalFixture(manifest); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	module := sdk.Module{Manifest: manifest, Handlers: map[string]sdk.Handler{}}
	if manifest.Contract.Has(sdk.AgentWiring) {
		module.Handlers[sdk.MethodAgentInspect] = func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var request sdk.AgentInspectRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			if request.Binding != nil {
				return sdk.AgentInspectResult{Connected: request.Binding.Connected, Values: request.Binding.Clone().Values}, nil
			}
			_, values, err := settings(request.Settings)
			if err != nil {
				return nil, err
			}
			return sdk.AgentInspectResult{Connected: values["gateway"] != "", Values: map[string]string{"model": values["model"]}}, nil
		}
		module.Handlers[sdk.MethodAgentPlan] = func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var request sdk.AgentPlanRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			var opts options
			if err := json.Unmarshal(request.Options, &opts); err != nil {
				return nil, err
			}
			if opts.PortalEndpoint != "" {
				return portalPlan(request, opts)
			}
			var change *sdk.AgentBindingChange
			if request.Binding != nil {
				change = &sdk.AgentBindingChange{Revision: request.Binding.Revision, Connected: request.Binding.Connected, Values: request.Binding.Clone().Values}
				switch request.Action {
				case "connect":
					change.Connected = true
					for _, descriptor := range manifest.Agents {
						if descriptor.ID == request.ID && descriptor.Launch != nil && descriptor.Launch.Model != "" && change.Values["model"] == "" {
							change.Values["model"] = "magpie/test-model"
						}
					}
				case "set":
					change.Values[opts.Field], change.Connected = opts.Value, true
				case "disconnect":
					change.Connected = false
				}
				var files struct {
					Files []snapshot `json:"files"`
				}
				if err := json.Unmarshal(request.Settings, &files); err != nil {
					return nil, err
				}
				if len(files.Files) == 0 {
					return sdk.AgentPlan{Binding: change}, nil
				}
			}
			file, values, err := settings(request.Settings)
			if err != nil {
				return nil, err
			}
			switch request.Action {
			case "connect", "sync", "set":
				values["gateway"], values["key"] = opts.Gateway, opts.Key
				if request.Action == "set" {
					values[opts.Field] = opts.Value
				}
			case "disconnect":
				previous := map[string]string{}
				if len(opts.Previous) != 0 && opts.Previous[0].Exists {
					if err := json.Unmarshal(opts.Previous[0].Body, &previous); err != nil {
						return nil, err
					}
				}
				for _, key := range []string{"gateway", "key", "model"} {
					if key == "model" && !strings.HasPrefix(values[key], "magpie/") {
						continue
					}
					if value, exists := previous[key]; exists {
						values[key] = value
					} else {
						delete(values, key)
					}
				}
			default:
				return nil, fmt.Errorf("unexpected action")
			}
			body, err := json.Marshal(values)
			if err != nil {
				return nil, err
			}
			return sdk.AgentPlan{Binding: change, Files: []sdk.FileChange{{Path: file.Path, Body: body, BeforeHash: file.BeforeHash}}}, nil
		}
	}
	if manifest.Contract.Has(sdk.SessionMigration) {
		module.Handlers[sdk.MethodSessionConvert] = func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var request sdk.SessionRequest
			if err := json.Unmarshal(call.Params, &request); err != nil {
				return nil, err
			}
			body, err := json.Marshal(struct {
				Source  []sdk.SessionDocument `json:"source"`
				Options json.RawMessage       `json:"options"`
			}{request.Files, request.Options})
			if err != nil {
				return nil, err
			}
			return sdk.SessionResult{ID: "converted-session", Files: []sdk.SessionDocument{
				{Path: "converted-session.jsonl", Format: request.To, Body: body},
			}}, nil
		}
	}
	if manifest.Contract.Has(sdk.SessionSource) {
		module.Handlers[sdk.MethodSessionSourceRead] = func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			request, err := sdk.DecodeSessionSourceRequest(manifest, call.Params)
			if err != nil {
				return nil, err
			}
			if request.Mode != "summary" {
				return nil, fmt.Errorf("unexpected fixture read mode %q", request.Mode)
			}
			return sdk.SessionSourceReadResult{Mode: request.Mode, SessionID: request.Locator.SessionID,
				Summary: &sdk.SessionSourceSummary{Title: "Delegated fixture", Cwd: "/work",
					Start: "2026-11-12T12:00:00Z", Last: "2026-11-12T12:00:00Z"}}, nil
		}
	}
	if err := sdk.Serve(context.Background(), os.Stdin, os.Stdout, module); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func portalPlan(request sdk.AgentPlanRequest, opts options) (sdk.AgentPlan, error) {
	if request.Binding == nil || opts.Key != "" || !strings.HasPrefix(opts.PortalKey, "sk-magpie-fixture-") ||
		!strings.HasSuffix(opts.PortalEndpoint, "/agent/"+request.ID+"/native") {
		return sdk.AgentPlan{}, fmt.Errorf("portal plan missing its front credential or received gateway authority")
	}
	var settings struct {
		Files []sdk.ActionSettingFile `json:"files"`
	}
	if err := json.Unmarshal(request.Settings, &settings); err != nil {
		return sdk.AgentPlan{}, err
	}
	result := sdk.AgentPlan{Binding: &sdk.AgentBindingChange{
		Revision: request.Binding.Revision, Connected: request.Action != "disconnect", Values: request.Binding.Clone().Values,
	}}
	if request.Action == "set" {
		if opts.Field != "model" {
			return sdk.AgentPlan{}, errors.New("portal fixture requires a model pick")
		}
		result.Binding.Values[opts.Field] = strings.TrimPrefix(opts.Value, "magpie/")
	}
	if result.Binding.Connected && result.Binding.Values["model"] == "" {
		return sdk.AgentPlan{}, errors.New("select an explicit gateway model")
	}
	if !request.Binding.Connected && len(opts.OwnedFiles) != 0 {
		return sdk.AgentPlan{}, errors.New("the Devin CLI profile requires an active owned binding")
	}
	if request.Binding.Connected && (len(opts.OwnedFiles) != len(settings.Files) || len(opts.Previous) != len(settings.Files)) {
		return sdk.AgentPlan{}, fmt.Errorf("portal ownership snapshots missing")
	}
	for index, current := range settings.Files {
		if request.Binding.Connected && opts.OwnedFiles[index].BeforeHash != current.BeforeHash {
			return sdk.AgentPlan{}, fmt.Errorf("portal owned snapshot changed")
		}
		change := sdk.FileChange{
			Path: current.Path, BeforeHash: current.BeforeHash, Mode: 0o600, Body: []byte(opts.PortalEndpoint + "\n" + opts.PortalKey),
		}
		if current.Path == ".local/share/devin/credentials.toml" {
			url := strconv.Quote(opts.PortalEndpoint)
			change.Body = []byte("windsurf_api_key = " + strconv.Quote(opts.PortalKey) + "\n" +
				"api_server_url = " + url + "\ndevin_webapp_host = " + url + "\ndevin_api_url = " + url + "\n")
		}
		if request.Action == "disconnect" {
			old := opts.Previous[index]
			change.Mode, change.Body, change.Remove = old.Mode, old.Body, !old.Exists
		}
		if current.Exists == !change.Remove && current.Mode == change.Mode && string(current.Body) == string(change.Body) {
			continue
		}
		result.Files = append(result.Files, change)
	}
	return result, nil
}

func servePortalFixture(root sdk.Manifest) error {
	manifest, err := sdk.ServiceManifest(root, "portal")
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var configured sdk.AgentPortalConfigure
	module := sdk.Module{Manifest: manifest}
	module.Actions = map[string]sdk.Handler{
		"portal.configure": func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
			var config sdk.AgentPortalConfigure
			if json.Unmarshal(call.Params, &config) != nil ||
				config.GatewayKey == "" || config.GatewayKey == config.PortalKey || config.Revision == "" ||
				!strings.HasSuffix(config.Gateway, "/agent/devin-native") {
				return nil, errors.New("bad fixture portal authority")
			}
			revision, err := strconv.ParseUint(config.Revision, 10, 64)
			if err != nil || revision == 0 {
				return nil, errors.New("invalid fixture portal revision")
			}
			mu.Lock()
			defer mu.Unlock()
			previous, _ := strconv.ParseUint(configured.Revision, 10, 64)
			if revision < previous || revision == previous && configured != config {
				return nil, errors.New("stale fixture portal configuration")
			}
			configured = config
			return map[string]string{"revision": config.Revision}, nil
		},
	}
	module.Start = func(_ context.Context, component sdk.ModuleContext) (sdk.ModuleReady, func(), error) {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return sdk.ModuleReady{}, nil, err
		}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for name, values := range component.HTTPHeaders() {
				w.Header()[name] = values
			}
			mu.Lock()
			config := configured
			mu.Unlock()
			if config.PortalKey == "" || r.Header.Get("Authorization") != "Bearer "+config.PortalKey {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, 256))
			if err != nil || string(body) != "native request" || r.URL.Path != "/exa.Service/Method" {
				http.Error(w, "bad native request", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, config.Model)
		})}
		go func() { _ = server.Serve(listener) }()
		return sdk.ModuleReady{Endpoints: map[string]string{"native": "http://" + listener.Addr().String()}}, func() { _ = server.Close() }, nil
	}
	return sdk.Serve(context.Background(), os.Stdin, os.Stdout, module)
}
