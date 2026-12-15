package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

// Raw result JSON deliberately lets the same ordinary worker regression run
// against the predecessor which has no final-refusal DTO yet.
const policyRouteWorker = `package main
import("context";"encoding/json";"net/http";"os";"bytes";"io"; sdk "github.com/yetone/magpie/pkg/extension")
func main(){
 raw,_:=os.ReadFile(sdk.ManifestFile);var manifest sdk.Manifest;json.Unmarshal(raw,&manifest)
 module:=sdk.Module{Manifest:manifest,Handlers:map[string]sdk.Handler{
 sdk.MethodProviderExecute:func(ctx context.Context,call sdk.Call,stream *sdk.Stream)(any,error){
  var request sdk.ExecuteRequest;if err:=json.Unmarshal(call.Params,&request);err!=nil{return nil,err}
  var auth struct{URL string};if err:=json.Unmarshal(call.Auth,&auth);err!=nil{return nil,err}
  body,_:=json.Marshal(map[string]any{"account":call.Scope.Account,"generation":call.Scope.Generation,"model":request.Model,"operation":call.Scope.Operation,"protocol":request.Protocol,"body":request.Body,"options":request.Options})
  req,_:=http.NewRequestWithContext(ctx,"POST",auth.URL,bytes.NewReader(body));res,err:=http.DefaultClient.Do(req);if err!=nil{return nil,err}
  raw,err:=io.ReadAll(res.Body);res.Body.Close();if err!=nil{return nil,err}
  var reply map[string]any;if err:=json.Unmarshal(raw,&reply);err!=nil{return nil,err}
  if reply["inferenceTimeout"]==true {
   if reply["accepted"]==true {
    if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err}
   }
   return nil,&sdk.Error{Code:"inference_unpublished_timeout",Message:"fixture inference timeout",Outcome:"uncertain"}
  }
  if reply["inferenceInterrupted"]==true {
   switch reply["event"] {
   case "accepted":
    if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err}
   case "headers","data":
    if err:=stream.Emit(ctx,"headers",sdk.HeadersEvent{Status:http.StatusOK,Headers:http.Header{"Content-Type":{"application/json"}}});err!=nil{return nil,err}
    if reply["event"]=="data" {
     if err:=stream.Emit(ctx,"data",[]byte("{\"id\":\"fixture\",\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"alice\"},\"finish_reason\":\"stop\"}]}"));err!=nil{return nil,err}
    }
   }
   code,outcome:="inference_unpublished_interrupted","uncertain"
   if said,ok:=reply["code"].(string);ok&&said!=""{code=said}
   if said,ok:=reply["outcome"].(string);ok&&said!=""{outcome=said}
   return nil,&sdk.Error{Code:code,Message:"fixture inference interrupted",Outcome:outcome}
  }
  if reply["waitForCancel"]==true {
   if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err}
   if prefix,ok:=reply["prefix"].(string);ok{
    headers:=sdk.HeadersEvent{Status:http.StatusOK,Headers:http.Header{"Content-Type":{"text/event-stream"}}}
    if err:=stream.Emit(ctx,"headers",headers);err!=nil{return nil,err}
    if err:=stream.Emit(ctx,"data",[]byte(prefix));err!=nil{return nil,err}
   }
   req,err:=http.NewRequestWithContext(ctx,"POST",auth.URL+"?accepted=1",bytes.NewReader(body));if err!=nil{return nil,err}
   res,err:=http.DefaultClient.Do(req);if err!=nil{return nil,err}
   res.Body.Close()
   return nil,ctx.Err()
  }
  if status,ok:=reply["notStartedStatus"].(float64);ok{
   return sdk.ExecuteResult{Status:int(status),Outcome:"not-started"},nil
  }
  if data,ok:=reply["wireBody"].(string);ok{
   status:=int(reply["status"].(float64));outcome:=reply["outcome"].(string)
   if outcome=="accepted" {
    if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err}
    outcome="completed"
   }
   contentType:="application/json"
   if status==http.StatusOK {contentType="text/event-stream"}
   if err:=stream.Emit(ctx,"headers",sdk.HeadersEvent{Status:status,Headers:http.Header{"Content-Type":{contentType}}});err!=nil{return nil,err}
   if err:=stream.Emit(ctx,"data",[]byte(data));err!=nil{return nil,err}
   return sdk.ExecuteResult{Status:status,Outcome:outcome},nil
  }
  if chunk, ok := reply["chatStream"].(string); ok {
   if err := stream.Emit(ctx, "accepted", sdk.AcceptedEvent{OperationID: call.Scope.Operation}); err != nil {
    return nil, err
   }
   headers := sdk.HeadersEvent{Status: http.StatusOK, Headers: http.Header{"Content-Type": {"text/event-stream"}}}
   if err := stream.Emit(ctx, "headers", headers); err != nil {
    return nil, err
   }
   if chunk != "" {
    if err := stream.Emit(ctx, "data", []byte(chunk)); err != nil {
     return nil, err
    }
   }
   return sdk.ExecuteResult{Status: http.StatusOK, Outcome: "completed"}, nil
  }
  if reply["accepted"]==true {if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err};delete(reply,"accepted")}
  if reply["refusal"]!=nil{
   switch reply["handoffEvent"] {
   case "headers":
    if err:=stream.Emit(ctx,"headers",sdk.HeadersEvent{Status:http.StatusTooManyRequests});err!=nil{return nil,err}
   case "usage":
    if err:=stream.Emit(ctx,"usage",sdk.Usage{InputTokens:17});err!=nil{return nil,err}
   }
   delete(reply,"handoffEvent")
   return reply,nil
  }
  if err:=stream.Emit(ctx,"accepted",sdk.AcceptedEvent{OperationID:call.Scope.Operation});err!=nil{return nil,err}
  answer:=call.Scope.Account
  if said,ok:=reply["chatAnswer"].(string);ok{answer=said}
  content,_:=json.Marshal(map[string]any{"id":"fixture","model":request.Model,"choices":[]any{map[string]any{"index":0,"message":map[string]string{"role":"assistant","content":answer},"finish_reason":"stop"}}})
  var usage *sdk.Usage
  if request.Operation==sdk.OperationEmbeddings {content=[]byte("{\"data\":[{\"index\":0,\"embedding\":[0.5]}]}")}
  if request.Operation=="systemone" {content=[]byte("{\"answers\":{\"safe\":{\"type\":\"noul\",\"noul\":0.93},\"intent\":{\"type\":\"choice\",\"choice\":\"safe\",\"confidence\":0.93},\"levels\":{\"noul\":0}},\"usage\":{\"input_tokens\":41,\"output_tokens\":3}}");usage=&sdk.Usage{InputTokens:41,OutputTokens:3}}
  if err:=stream.Emit(ctx,"headers",sdk.HeadersEvent{Status:200,Headers:http.Header{"Content-Type":{"application/json"}}});err!=nil{return nil,err}
  if err:=stream.Emit(ctx,"data",content);err!=nil{return nil,err}
  return sdk.ExecuteResult{Status:200,Outcome:"completed",Usage:usage},nil
 }}}
 if manifest.Contract.Has(sdk.ModelDiscovery){module.Handlers[sdk.MethodProviderModels]=func(ctx context.Context,call sdk.Call,_ *sdk.Stream)(any,error){
  var query sdk.ModelsRequest;json.Unmarshal(call.Params,&query)
  if q:=query.LookupWireModel;q!=nil {
   wire:=q.Model
   if call.Scope.Account!="bob" || q.Protocol!="chat" {return nil,&sdk.Error{Code:"invalid_params",Message:"wrong lookup binding"}}
   if wire=="paused-probe" {
    var auth struct{URL string};if err:=json.Unmarshal(call.Auth,&auth);err!=nil{return nil,err}
    req,_:=http.NewRequestWithContext(ctx,"POST",auth.URL+"?lookup="+call.Scope.Account,nil);res,err:=http.DefaultClient.Do(req);if err!=nil{return nil,err};res.Body.Close()
   }
   if wire=="unresolved" {return nil,&sdk.Error{Code:"invalid_params",Message:"model absent from account catalog"}}
   var controls map[string]string; if err:=json.Unmarshal(q.Controls,&controls);err!=nil{return nil,err}
   if wire=="swe-2" {switch controls["reasoning_effort"] {case "low":wire="swe-2-low";case "high", "":wire="swe-2-high";default:return nil,&sdk.Error{Code:"invalid_params",Message:"unexpected effort"}}}
   return map[string]string{"wireModel":wire},nil
  }
  if manifest.ID!="fixture.codex-etag" {return sdk.ModelsResult{Models:manifest.Providers[0].Models},nil}
  var auth struct{URL string};if err:=json.Unmarshal(call.Auth,&auth);err!=nil{return nil,err}
  request,err:=http.NewRequestWithContext(ctx,"POST",auth.URL,nil);if err!=nil{return nil,err}
  response,err:=http.DefaultClient.Do(request);if err!=nil{return nil,err};defer response.Body.Close()
  var result sdk.ModelsResult;err=json.NewDecoder(response.Body).Decode(&result);return result,err
 }}
 for _,method:=range sdk.RequiredMethods(manifest){if module.Handlers[method]==nil{module.Handlers[method]=func(context.Context,sdk.Call,*sdk.Stream)(any,error){return nil,&sdk.Error{Code:"not_supported",Message:"fixture does not sign in",Outcome:"not-started"}}}}
 if sdk.Serve(context.Background(),os.Stdin,os.Stdout,module)!=nil{os.Exit(1)}
}`

func installPolicyRouteFixture(t *testing.T, handler http.HandlerFunc, options ...func(*sdk.Manifest)) string {
	t.Helper()
	fresh(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Setenv("MAGPIE_ADDR", "")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /execute", handler)
	vendor := httptest.NewServer(mux)
	t.Cleanup(vendor.Close)
	directory := t.TempDir()
	entry := "worker"
	if runtime.GOOS == "windows" {
		entry += ".exe"
	}
	source := filepath.Join(t.TempDir(), "worker.go")
	if err := os.WriteFile(source, []byte(policyRouteWorker), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-mod=readonly", "-o", filepath.Join(directory, entry), source)
	build.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build policy fixture: %v %s", err, out)
	}
	manifest := sdk.Manifest{Schema: sdk.ManifestSchema, ID: "fixture.policy", Version: "1.0.0", Runtime: "exec", Entry: entry,
		Contract:  sdk.Contract{Version: sdk.APIVersion{Major: 1, Minor: 12}, Capabilities: []sdk.Capability{sdk.OutboundExecutor, sdk.AccountAuth, sdk.RequestPolicy}},
		Providers: []sdk.ProviderDescriptor{{ID: "vendor", Name: "Fixture", Protocols: []protocolext.Protocol{"chat"}, Models: []sdk.Model{{ID: "free", Protocols: []protocolext.Protocol{"chat"}}, {ID: "paid", Protocols: []protocolext.Protocol{"chat"}}}}}}
	for _, option := range options {
		option(&manifest)
	}
	raw, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(directory, sdk.ManifestFile), raw, 0600); err != nil {
		t.Fatal(err)
	}
	manager := extensionhost.Default()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := manager.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	if _, err := manager.Install(ctx, directory); err != nil {
		t.Fatal(err)
	}
	auth, _ := json.Marshal(map[string]string{"url": vendor.URL + "/execute"})
	for _, account := range []string{"alice", "bob"} {
		if _, err := manager.Store().SaveAccount(extensionhost.Account{Plugin: manifest.ID, Provider: "vendor", ID: account, Auth: auth}, 0); err != nil {
			t.Fatal(err)
		}
	}
	provider.Changed()
	if manifest.Contract.Has(sdk.ModelDiscovery) {
		accounts, err := provider.ExtensionProviders()
		if err != nil {
			t.Fatal(err)
		}
		for _, account := range accounts {
			if _, err := account.Fetch(ctx); err != nil {
				t.Fatal(err)
			}
		}
		provider.Changed()
	}
	return provider.ExtensionProviderID(manifest.ID, "vendor")
}

func policyFixtureRefusal(class, scope string, windows []any, statuses ...int) map[string]any {
	status := http.StatusForbidden
	if len(statuses) > 0 {
		status = statuses[0]
	}
	return map[string]any{"status": status, "outcome": "not-started", "refusal": map[string]any{
		"step": "inference", "evidence": "rejected-before-effect",
		"facts": map[string]any{"status": status, "code": "denied", "message": "fixture refusal", "operation": "provider.execute", "phase": "response", "complete": true},
		"rules": []any{map[string]any{"id": "fixture.rule", "status": []int{status}, "code": "denied", "class": class, "scope": scope}}, "windows": windows}}
}

func TestMessagesDispatchRefusalFollowsExtensionExecution(t *testing.T) {
	for _, outcome := range []string{"not-started", "completed", "accepted"} {
		t.Run(outcome, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			refuse := true
			id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				var input struct {
					Account, Protocol string
					Generation        uint64
				}
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				calls = append(calls, input.Account+":"+input.Protocol)
				denied := refuse && input.Account == "alice" && input.Generation == 1
				mu.Unlock()
				wireBody, status, finish := sub2apiMessagesReply(), 200, "completed"
				if input.Protocol == "chat" {
					wireBody = sub2apiChatReply()
				} else if denied {
					wireBody, status, finish = sub2apiNoDispatch, 403, outcome
				}
				json.NewEncoder(writer).Encode(map[string]any{"wireBody": wireBody, "status": status, "outcome": finish})
			}, func(manifest *sdk.Manifest) {
				protocols := []protocolext.Protocol{"messages", "chat"}
				manifest.Providers[0].Protocols = protocols
				for index := range manifest.Providers[0].Models {
					manifest.Providers[0].Models[index].Protocols = protocols
				}
			})
			for _, group := range []struct{ name, account, model string }{
				{"Alice first", "alice", "free"},
				{"Alice second", "alice", "paid"},
				{"Bob first", "bob", "free"},
			} {
				if err := provider.SaveGroup(provider.Group{Name: group.name, Members: []string{id + "/" + group.model},
					Accounts: []string{id + "/" + group.account}, Routing: provider.Ordered}); err != nil {
					t.Fatal(err)
				}
			}
			handler := New().Handler()
			check := func(model string, status int, reply, want string) {
				t.Helper()
				answer := sub2apiCall(handler, "/v1/messages", "group/"+model)
				mu.Lock()
				hits := strings.Join(calls, " ")
				calls = nil
				mu.Unlock()
				if answer.Code != status || !strings.Contains(answer.Body.String(), reply) || hits != want {
					t.Errorf("%s: status %d want %d, calls %q want %q: %s", model, answer.Code, status, hits, want, answer.Body)
				}
			}
			if outcome != "not-started" {
				check("alice-first", 409, "automatic replay stopped", "alice:anthropic")
				mu.Lock()
				refuse = false
				mu.Unlock()
				check("alice-first", 200, "messages reply", "alice:anthropic")
				return
			}
			check("alice-first", 200, "chat fallback", "alice:anthropic alice:chat")
			check("alice-second", 200, "chat fallback", "alice:chat")
			check("bob-first", 200, "messages reply", "bob:anthropic")
			manager := extensionhost.Default()
			if _, err := manager.CompareAndSwapModuleConfig(t.Context(), "fixture.policy", "0", json.RawMessage(`{"revision":"new"}`)); err != nil {
				t.Fatal(err)
			}
			provider.Changed()
			check("alice-first", 200, "chat fallback", "alice:anthropic alice:chat")
			installed, err := manager.List()
			if err != nil || len(installed) != 1 {
				t.Fatalf("installed modules %d: %v", len(installed), err)
			}
			source := t.TempDir()
			manifest := installed[0].Manifest
			manifest.Version = "1.0.1"
			entry, err := os.ReadFile(filepath.Join(filepath.Dir(extensionhost.CatalogPath()), installed[0].Directory, manifest.Entry))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, manifest.Entry), entry, 0700); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, sdk.ManifestFile), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Install(t.Context(), source); err != nil {
				t.Fatal(err)
			}
			provider.Changed()
			check("alice-first", 200, "chat fallback", "alice:anthropic alice:chat")
			store := manager.Store()
			account, err := store.GetAccount("fixture.policy", "vendor", "alice")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SaveAccount(account, account.Generation); err != nil {
				t.Fatal(err)
			}
			provider.Changed()
			check("alice-first", 200, "messages reply", "alice:anthropic")
		})
	}
}

func TestRequestDispositionInvalidRequestDoesNotEnumerateAccounts(t *testing.T) {
	var mutex sync.Mutex
	var accounts []string
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Account string }
		json.NewDecoder(r.Body).Decode(&input)
		mutex.Lock()
		accounts = append(accounts, input.Account)
		mutex.Unlock()
		json.NewEncoder(w).Encode(policyFixtureRefusal("request-refusal", "request", nil))
	})
	response := mediaFixtureCall(New().Front(), "POST", "/v1/chat/completions", `{"model":"`+id+`/free","messages":[{"role":"user","content":"hi"}]}`)
	mutex.Lock()
	defer mutex.Unlock()
	if response.Code != 403 || len(accounts) != 1 {
		t.Fatalf("status=%d accounts=%v body=%s", response.Code, accounts, response.Body)
	}
}

func TestRequestDispositionLocalQueueHandoff(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		single     bool
		noRetries  bool
		accepted   bool
		undeclared bool
		wantStatus int
		wantCalls  string
	}{
		{name: "ready sibling", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "no eligible candidate", single: true, wantStatus: 429, wantCalls: "alice"},
		{name: "exhausted dispatch budget", noRetries: true, wantStatus: 429, wantCalls: "alice"},
		{name: "accepted workflow", accepted: true, wantStatus: 409, wantCalls: "alice"},
		{name: "missing capability", undeclared: true, wantStatus: 409, wantCalls: "alice"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var mutex sync.Mutex
			var calls []string
			result := sdk.HandoffExecution("local-queue", "queue-timeout", "local queue exhausted", new(int64(5000)))
			reply, err := json.Marshal(struct {
				sdk.ExecuteResult
				Accepted bool `json:"accepted,omitempty"`
			}{result, scenario.accepted})
			if err != nil {
				t.Fatal(err)
			}
			id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				var input struct{ Account string }
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
					t.Error(err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				mutex.Lock()
				calls = append(calls, input.Account)
				mutex.Unlock()
				if input.Account == "alice" {
					writer.Write(reply)
					return
				}
				io.WriteString(writer, `{}`)
			}, func(manifest *sdk.Manifest) {
				if !scenario.undeclared {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.RequestHandoff)
				}
			})
			if scenario.single {
				if err := extensionhost.Default().Store().DeleteAccount("fixture.policy", "vendor", "bob", 1); err != nil {
					t.Fatal(err)
				}
				provider.Changed()
			}
			if scenario.noRetries {
				zero := 0
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &zero}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
			}

			server := New()
			t.Cleanup(server.idle.stop)
			body := `{"model":"` + id + `/free","messages":[{"role":"user","content":"local queue"}]}`
			response := mediaFixtureCall(server.Front(), "POST", "/v1/chat/completions", body)
			mutex.Lock()
			gotCalls := strings.Join(calls, ",")
			mutex.Unlock()
			if response.Code != scenario.wantStatus || gotCalls != scenario.wantCalls {
				t.Fatalf("status=%d calls=%s body=%s", response.Code, gotCalls, response.Body)
			}
			if scenario.wantStatus == http.StatusOK && !strings.Contains(response.Body.String(), `"content":"bob"`) {
				t.Fatalf("ready sibling did not serve reply: %s", response.Body)
			}
			if scenario.wantStatus == 429 && (response.Header().Get("Retry-After") == "" || !strings.Contains(response.Body.String(), "local admission capacity")) {
				t.Fatalf("missing local retry hint: headers=%v body=%s", response.Header(), response.Body)
			}
			if scenario.accepted || scenario.undeclared {
				return
			}
			tries := lastRoute(server).Tries
			if len(tries) != strings.Count(scenario.wantCalls, ",")+1 || tries[0].Status != 429 || tries[0].Again != 0 ||
				tries[0].Rest != nil || tries[0].UpstreamFailure != (usage.UpstreamFailure{}) {
				t.Fatalf("local handoff waited, rested, or looked like an upstream failure: %+v", tries)
			}
			records := decisionUsageRecords(t)
			if len(records) != 1 || records[0].Status != scenario.wantStatus || records[0].UpstreamFailure != (usage.UpstreamFailure{}) {
				t.Fatalf("request usage must keep final status without an upstream failure: %+v", records)
			}
			if scenario.single {
				second := mediaFixtureCall(server.Front(), "POST", "/v1/chat/completions", body)
				mutex.Lock()
				gotCalls = strings.Join(calls, ",")
				mutex.Unlock()
				if second.Code != 429 || gotCalls != "alice,alice" {
					t.Fatalf("independent request must reach local queue: status=%d calls=%s body=%s", second.Code, gotCalls, second.Body)
				}
			}
		})
	}
}

func TestRequestDispositionLocalHandoffReplayFence(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		event      string
		usage      *sdk.Usage
		undeclared bool
		incomplete bool
	}{
		{name: "published headers", event: "headers"},
		{name: "published usage", event: "usage"},
		{name: "final usage", usage: &sdk.Usage{InputTokens: 17}},
		{name: "undeclared capability", undeclared: true},
		{name: "incomplete facts", incomplete: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			result := sdk.HandoffExecution("local-queue", "queue-timeout", "local queue exhausted", nil)
			result.Usage = scenario.usage
			result.Refusal.Facts.Complete = !scenario.incomplete
			reply, err := json.Marshal(struct {
				sdk.ExecuteResult
				HandoffEvent string `json:"handoffEvent,omitempty"`
			}{result, scenario.event})
			if err != nil {
				t.Fatal(err)
			}
			var mutex sync.Mutex
			var calls []struct{ Account, Operation string }
			id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				var call struct{ Account, Operation string }
				if err := json.NewDecoder(request.Body).Decode(&call); err != nil {
					t.Error(err)
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				mutex.Lock()
				calls = append(calls, call)
				mutex.Unlock()
				if call.Account == "alice" {
					writer.Write(reply)
				} else {
					io.WriteString(writer, `{}`)
				}
			}, func(manifest *sdk.Manifest) {
				if !scenario.undeclared {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.RequestHandoff)
				}
			})
			server := New()
			t.Cleanup(server.idle.stop)
			ctx := extensionhost.WithRequestMetadata(t.Context(), extensionhost.RequestMetadata{
				Plugin: "fixture.policy", RequestID: "stable-handoff-request", CallerID: "fixture-caller",
			})
			send := func() *httptest.ResponseRecorder {
				body := `{"model":"` + id + `/free","messages":[{"role":"user","content":"handoff fence"}]}`
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
				request.RemoteAddr = "127.0.0.1:12345"
				response := httptest.NewRecorder()
				server.Front().ServeHTTP(response, request)
				return response
			}
			first := send()
			if first.Code != http.StatusConflict || first.Header().Get("X-Should-Retry") != "false" {
				t.Errorf("contradictory handoff reached fallback or lost the replay fence: status=%d body=%s", first.Code, first.Body)
			}
			mutex.Lock()
			operation := ""
			if len(calls) > 0 && calls[0].Account == "alice" {
				operation = calls[0].Operation
			}
			mutex.Unlock()
			receipt, err := extensionhost.Default().Store().Operation("fixture.policy", operation)
			if err != nil || receipt.State != "uncertain" {
				t.Errorf("contradictory handoff must persist an uncertain receipt: state=%q err=%v", receipt.State, err)
			}
			repeated := send()
			if repeated.Code != http.StatusConflict {
				t.Errorf("same request ID lost its durable replay fence: status=%d body=%s", repeated.Code, repeated.Body)
			}
			mutex.Lock()
			defer mutex.Unlock()
			if len(calls) != 1 {
				t.Errorf("contradictory handoff reached a sibling or replayed the original account: %+v", calls)
			}
		})
	}
}

func TestInferenceTimeoutHandsOffBeforeClientError(t *testing.T) {
	for _, test := range []struct {
		name, model, event, client, responsesFlags   string
		noRetries, undeclared, streaming, namedWrite bool
		native, legacy, alternateModel               bool
		wantStatus                                   int
		wantCalls                                    string
	}{
		{name: "native sibling", model: "free", native: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "streamed paid sibling", model: "paid", streaming: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "paid Messages through Chat", model: "paid", client: "messages", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "paid Responses through Chat", model: "paid", client: "responses", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "no handoff for a background job", model: "paid", client: "responses", responsesFlags: `,"background":true`, wantStatus: 504, wantCalls: "alice"},
		{name: "no handoff for a provider conversation", model: "paid", client: "responses", responsesFlags: `,"conversation":"conv_fixture"`, wantStatus: 504, wantCalls: "alice"},
		{name: "retry budget exhausted", model: "free", noRetries: true, wantStatus: 504, wantCalls: "alice"},
		{name: "native paid sibling", model: "paid", native: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "ordinary alternate model", model: "free", alternateModel: true, wantStatus: 200, wantCalls: "alice,alice"},
		{name: "native shared operation fence", model: "free", alternateModel: true, native: true, wantStatus: 504, wantCalls: "alice"},
		{name: "legacy native free", model: "free", legacy: true, native: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "legacy native paid", model: "paid", legacy: true, native: true, wantStatus: 409, wantCalls: "alice"},
		{name: "accepted event", model: "free", event: "accepted", wantStatus: 409, wantCalls: "alice"},
		{name: "missing capability", model: "free", undeclared: true, wantStatus: 409, wantCalls: "alice"},
		{name: "named write", model: "fixture-movie", namedWrite: true, wantStatus: 409, wantCalls: "alice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mutex sync.Mutex
			var calls []string
			var firstOperation string
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var input struct{ Account, Model, Operation string }
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				mutex.Lock()
				calls = append(calls, input.Account)
				if firstOperation == "" {
					firstOperation = input.Operation
				}
				mutex.Unlock()
				if input.Account == "alice" && (!test.alternateModel || input.Model == test.model) {
					json.NewEncoder(w).Encode(map[string]bool{"inferenceTimeout": true, "accepted": test.event == "accepted"})
					return
				}
				if test.streaming || test.client != "" {
					json.NewEncoder(w).Encode(map[string]string{"chatStream": "data: {\"id\":\"bob\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"bob\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"bob\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"})
					return
				}
				io.WriteString(w, `{}`)
			}, func(manifest *sdk.Manifest) {
				if test.namedWrite {
					videoPolicyManifest(manifest)
				}
				if test.responsesFlags != "" {
					manifest.Providers[0].Protocols = []protocolext.Protocol{"responses"}
					for i := range manifest.Providers[0].Models {
						manifest.Providers[0].Models[i].Protocols = []protocolext.Protocol{"responses"}
					}
				}
				manifest.Providers[0].Models[0].Free = true
				if test.legacy {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.InboundCodec, sdk.RequestInferenceHandoff)
					manifest.Inbounds = []sdk.InboundDescriptor{{ID: "fixture", Path: "/fixture/infer"}}
				} else if !test.undeclared {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.RequestInferenceTransportHandoff)
				}
			})
			if test.noRetries {
				zero := 0
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &zero}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
			}
			members := []string{id + "/" + test.model}
			if test.alternateModel {
				members = []string{provider.WithMemberAccount(id+"/free", "alice"), provider.WithMemberAccount(id+"/paid", "alice")}
			}
			if err := provider.SaveGroup(provider.Group{ID: "inference-fixture", Name: "Inference fixture", Routing: "order", Members: members}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			ctx := t.Context()
			if test.native {
				ctx = extensionhost.WithRequestMetadata(ctx, extensionhost.RequestMetadata{
					Plugin: "fixture.policy", RequestID: "inference-timeout-fixture", CallerID: "fixture-caller",
					Value: json.RawMessage(`{"handle":"fixture"}`),
				})
			}
			var response *httptest.ResponseRecorder
			if test.namedWrite {
				response = videoFixtureCall(ctx, server.Front(), "", `{"model":"group/inference-fixture","prompt":"continue"}`)
			} else {
				path := "/v1/chat/completions"
				body := fmt.Sprintf(`{"model":"group/inference-fixture","stream":%t,"messages":[{"role":"user","content":"continue"}]}`, test.streaming)
				switch test.client {
				case "messages":
					path = "/v1/messages"
					body = `{"model":"group/inference-fixture","max_tokens":16,"messages":[{"role":"user","content":"continue"}]}`
				case "responses":
					path = "/v1/responses"
					body = `{"model":"group/inference-fixture","input":"continue"` + test.responsesFlags + "}"
				}
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
				request.RemoteAddr = "127.0.0.1:12345"
				response = httptest.NewRecorder()
				server.Front().ServeHTTP(response, request)
			}
			mutex.Lock()
			gotCalls, operation := strings.Join(calls, ","), firstOperation
			mutex.Unlock()
			if response.Code != test.wantStatus || gotCalls != test.wantCalls {
				t.Fatalf("status=%d calls=%s body=%s", response.Code, gotCalls, response.Body)
			}
			receipt, err := extensionhost.Default().Store().Operation("fixture.policy", operation)
			if err != nil || receipt.State != "uncertain" {
				t.Fatalf("lost original uncertain receipt: state=%q err=%v", receipt.State, err)
			}
			if test.wantStatus == 200 {
				wire := response.Body.String()
				answer := "bob"
				if test.alternateModel {
					answer = "alice"
				}
				field := "content"
				if test.client != "" {
					field = "text"
				}
				if !strings.Contains(wire, `"`+field+`":"`+answer+`"`) || strings.Contains(wire, "timed out") || strings.Contains(wire, "uncertain") {
					t.Fatalf("an internal attempt reached the client: %s", wire)
				}
				tries := lastRoute(server).Tries
				if len(tries) != 2 || tries[0].Status != 504 || tries[0].Rest != nil || tries[0].UpstreamFailure != (usage.UpstreamFailure{}) {
					t.Fatalf("unexpected timeout routing: %+v", tries)
				}
			}
		})
	}
}

// The sibling of TestInferenceTimeoutHandsOffBeforeClientError: a granted
// inference reply that ended before any output was relayed is handed off by
// the rule a transport timeout is, and only its rule, status and message
// differ.
func TestInferenceInterruptedHandsOffBeforeClientError(t *testing.T) {
	const message = "Selected route's reply ended before any output was relayed"
	for _, test := range []struct {
		name, model, event, client, responsesFlags, code, outcome string
		noRetries, undeclared, streaming, namedWrite              bool
		native, legacy, alternateModel, notStarted                bool
		wantStatus                                                int
		wantCalls                                                 string
	}{
		{name: "sibling answers", model: "free", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "streamed paid sibling", model: "paid", streaming: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "paid Messages through Chat", model: "paid", client: "messages", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "paid Responses through Chat", model: "paid", client: "responses", wantStatus: 200, wantCalls: "alice,bob"},
		{name: "no handoff for a background job", model: "paid", client: "responses", responsesFlags: `,"background":true`, wantStatus: 502, wantCalls: "alice"},
		{name: "no handoff for a provider conversation", model: "paid", client: "responses", responsesFlags: `,"conversation":"conv_fixture"`, wantStatus: 502, wantCalls: "alice"},
		{name: "retry budget exhausted", model: "free", noRetries: true, wantStatus: 502, wantCalls: "alice"},
		{name: "native paid sibling", model: "paid", native: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "ordinary alternate model", model: "free", alternateModel: true, wantStatus: 200, wantCalls: "alice,alice"},
		{name: "native shared operation fence", model: "free", alternateModel: true, native: true, wantStatus: 502, wantCalls: "alice"},
		{name: "legacy native free", model: "free", legacy: true, native: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "legacy native paid", model: "paid", legacy: true, native: true, wantStatus: 409, wantCalls: "alice"},
		{name: "accepted event", model: "free", event: "accepted", wantStatus: 409, wantCalls: "alice"},
		{name: "headers event", model: "free", event: "headers", wantStatus: 409, wantCalls: "alice"},
		{name: "data event", model: "free", event: "data", wantStatus: 409, wantCalls: "alice"},
		{name: "another code", model: "free", code: "inference_unpublished_other", wantStatus: 409, wantCalls: "alice"},
		{name: "not-started outcome", model: "free", outcome: "not-started", notStarted: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "not-started outcome of the timeout rule", model: "free", code: "inference_unpublished_timeout", outcome: "not-started", notStarted: true, wantStatus: 200, wantCalls: "alice,bob"},
		{name: "accepted outcome", model: "free", outcome: "accepted", wantStatus: 409, wantCalls: "alice"},
		{name: "missing capability", model: "free", undeclared: true, wantStatus: 409, wantCalls: "alice"},
		{name: "named write", model: "fixture-movie", namedWrite: true, wantStatus: 409, wantCalls: "alice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs *lockedLog
			if test.wantStatus == 200 || test.notStarted {
				logs = catchLog(t)
			}
			var mutex sync.Mutex
			var calls []string
			var firstOperation string
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var input struct{ Account, Model, Operation string }
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				mutex.Lock()
				calls = append(calls, input.Account)
				if firstOperation == "" {
					firstOperation = input.Operation
				}
				mutex.Unlock()
				if input.Account == "alice" && (!test.alternateModel || input.Model == test.model) {
					json.NewEncoder(w).Encode(map[string]any{"inferenceInterrupted": true, "event": test.event, "code": test.code, "outcome": test.outcome})
					return
				}
				if test.streaming || test.client != "" {
					json.NewEncoder(w).Encode(map[string]string{"chatStream": "data: {\"id\":\"bob\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"bob\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"bob\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"})
					return
				}
				io.WriteString(w, `{}`)
			}, func(manifest *sdk.Manifest) {
				if test.namedWrite {
					videoPolicyManifest(manifest)
				}
				if test.responsesFlags != "" {
					manifest.Providers[0].Protocols = []protocolext.Protocol{"responses"}
					for i := range manifest.Providers[0].Models {
						manifest.Providers[0].Models[i].Protocols = []protocolext.Protocol{"responses"}
					}
				}
				manifest.Providers[0].Models[0].Free = true
				if test.legacy {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.InboundCodec, sdk.RequestInferenceHandoff)
					manifest.Inbounds = []sdk.InboundDescriptor{{ID: "fixture", Path: "/fixture/infer"}}
				} else if !test.undeclared {
					manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.RequestInferenceTransportHandoff)
				}
			})
			if test.noRetries {
				zero := 0
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &zero}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
			}
			members := []string{id + "/" + test.model}
			if test.alternateModel {
				members = []string{provider.WithMemberAccount(id+"/free", "alice"), provider.WithMemberAccount(id+"/paid", "alice")}
			}
			if err := provider.SaveGroup(provider.Group{ID: "inference-fixture", Name: "Inference fixture", Routing: "order", Members: members}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			ctx := t.Context()
			if test.native {
				ctx = extensionhost.WithRequestMetadata(ctx, extensionhost.RequestMetadata{
					Plugin: "fixture.policy", RequestID: "inference-interrupted-fixture", CallerID: "fixture-caller",
					Value: json.RawMessage(`{"handle":"fixture"}`),
				})
			}
			var response *httptest.ResponseRecorder
			if test.namedWrite {
				response = videoFixtureCall(ctx, server.Front(), "", `{"model":"group/inference-fixture","prompt":"continue"}`)
			} else {
				path := "/v1/chat/completions"
				body := fmt.Sprintf(`{"model":"group/inference-fixture","stream":%t,"messages":[{"role":"user","content":"continue"}]}`, test.streaming)
				switch test.client {
				case "messages":
					path = "/v1/messages"
					body = `{"model":"group/inference-fixture","max_tokens":16,"messages":[{"role":"user","content":"continue"}]}`
				case "responses":
					path = "/v1/responses"
					body = `{"model":"group/inference-fixture","input":"continue"` + test.responsesFlags + "}"
				}
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
				request.RemoteAddr = "127.0.0.1:12345"
				response = httptest.NewRecorder()
				server.Front().ServeHTTP(response, request)
			}
			mutex.Lock()
			gotCalls, operation := strings.Join(calls, ","), firstOperation
			mutex.Unlock()
			if response.Code != test.wantStatus || gotCalls != test.wantCalls {
				t.Fatalf("status=%d calls=%s body=%s", response.Code, gotCalls, response.Body)
			}
			wantReceipt := "uncertain"
			if test.notStarted {
				wantReceipt = "not-started"
			}
			receipt, err := extensionhost.Default().Store().Operation("fixture.policy", operation)
			if err != nil || receipt.State != wantReceipt {
				t.Fatalf("original receipt: state=%q want=%q err=%v", receipt.State, wantReceipt, err)
			}
			switch {
			case test.notStarted:
				// A reply that says the operation never started is not a handoff,
				// for either rule. The ordinary not-started path serves a sibling
				// and no unpublished-inference rule is recorded.
				if body := response.Body.String(); !strings.Contains(body, `"content":"bob"`) || strings.Contains(logs.String(), "unpublished-inference") {
					t.Fatalf("a not-started reply was handed off or lost: body=%s log=%s", body, logs.String())
				}
			case test.wantStatus == 200:
				wire := response.Body.String()
				answer := "bob"
				if test.alternateModel {
					answer = "alice"
				}
				field := "content"
				if test.client != "" {
					field = "text"
				}
				if !strings.Contains(wire, `"`+field+`":"`+answer+`"`) || strings.Contains(wire, "uncertain") || strings.Contains(wire, "ended before any output") {
					t.Fatalf("an internal attempt reached the client: %s", wire)
				}
				tries := lastRoute(server).Tries
				if len(tries) != 2 || tries[0].Status != 502 || tries[0].Fail != string(requestpolicy.Outage) || tries[0].Error != message ||
					tries[0].Rest != nil || tries[0].UpstreamFailure != (usage.UpstreamFailure{}) {
					t.Fatalf("unexpected interrupted routing: %+v", tries)
				}
				if said := logs.String(); !strings.Contains(said, `rule="inference_unpublished_interrupted"`) || !strings.Contains(said, `reason="unpublished-inference-interrupted"`) {
					t.Fatalf("the first failure's rule and reason were not recorded: %s", said)
				}
			case test.wantStatus == 409:
				if body := response.Body.String(); !strings.Contains(body, "automatic replay stopped") {
					t.Fatalf("the operation fence was not the 409: %s", body)
				}
			case test.wantStatus == 502:
				// The client reads the gateway's own error in its protocol's
				// shape, never the provider bridge's internal refusal body.
				if body := response.Body.String(); !strings.Contains(body, message) || !strings.Contains(body, `"type":"api_error"`) ||
					strings.Contains(body, "transient-outage") || response.Header().Get("X-Should-Retry") != "false" {
					t.Fatalf("exhausted route: header=%q body=%s", response.Header().Get("X-Should-Retry"), body)
				}
			}
		})
	}
}

func TestRequestDispositionFreeWindowLeavesPaidAndSiblingEligible(t *testing.T) {
	var mutex sync.Mutex
	var calls []string
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var input struct{ Account, Model string }
		json.NewDecoder(r.Body).Decode(&input)
		mutex.Lock()
		calls = append(calls, input.Account+"/"+input.Model)
		mutex.Unlock()
		if input.Account == "alice" && input.Model == "free" {
			window := map[string]any{"id": "free-window", "models": []string{"free"}, "resetAt": time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)}
			json.NewEncoder(w).Encode(policyFixtureRefusal("quota", "model", []any{window}))
			return
		}
		io.WriteString(w, `{}`)
	})
	handler := New().Front()
	for _, model := range []string{"free", "paid", "free"} {
		response := mediaFixtureCall(handler, "POST", "/v1/chat/completions", `{"model":"`+id+`/`+model+`","messages":[{"role":"user","content":"hi `+model+`"}]}`)
		if response.Code != 200 {
			t.Fatalf("%s status=%d body=%s", model, response.Code, response.Body)
		}
	}
	mutex.Lock()
	defer mutex.Unlock()
	if got := strings.Join(calls, ","); got != "alice/free,bob/free,alice/paid,bob/free" {
		t.Fatalf("wrong account/model availability: %s", got)
	}
}

func TestRequestDispositionShortWaitHonorsActualDispatchTime(t *testing.T) {
	var mutex sync.Mutex
	var accounts []string
	var first, second, reset time.Time
	id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		var input struct{ Account string }
		json.NewDecoder(request.Body).Decode(&input)
		mutex.Lock()
		accounts = append(accounts, input.Account)
		number := len(accounts)
		if number == 1 {
			first = time.Now()
			reset = first.Add(150 * time.Millisecond)
		} else {
			second = time.Now()
		}
		deadline := reset
		mutex.Unlock()
		if number == 1 {
			json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account", []any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}))
			return
		}
		io.WriteString(writer, `{}`)
	})
	current := settings.Load()
	if err := json.Unmarshal([]byte(`{"requestPolicy":{"defaults":{"baseDelayMs":0,"shortWaitMs":500,"maxDelayMs":1000,"maxRetries":1,"maxTotalRetries":1}}}`), &current); err != nil {
		t.Fatal(err)
	}
	if err := settings.Save(current); err != nil {
		t.Fatal(err)
	}
	response := mediaFixtureCall(New().Front(), "POST", "/v1/chat/completions", `{"model":"`+id+`/free","messages":[{"role":"user","content":"short wait"}]}`)
	mutex.Lock()
	defer mutex.Unlock()
	if response.Code != 200 || strings.Join(accounts, ",") != "alice,alice" || second.Before(reset) {
		t.Fatalf("status=%d accounts=%v elapsed=%v minimum=%v body=%s", response.Code, accounts, second.Sub(first), reset.Sub(first), response.Body)
	}
}

func TestFinalRefusalWaitStopsWhenCallerCancels(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		operation        sdk.ProviderOperation
		kind             string
	}{
		{"chat", "/v1/chat/completions", `{"model":"%s","messages":[{"role":"user","content":"hello"}]}`, "", ""},
		{"retrieval", "/v1/embeddings", `{"model":"%s","input":"hello"}`, sdk.OperationEmbeddings, "embedding"},
		{"systemone", "/v1/systemone", `{"model":"%s","state":{"message":"hello"},"questions":{"intent":{"type":"choice"}}}`, sdk.OperationSystemOne, "decision"},
		{"classifier", "", "", sdk.OperationSystemOne, "decision"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				reset := time.Now().Add(15 * time.Second).UTC().Format(time.RFC3339Nano)
				json.NewEncoder(w).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": reset}}, http.StatusTooManyRequests))
			}, func(m *sdk.Manifest) {
				if tc.operation != "" {
					m.Contract.Capabilities = append(m.Contract.Capabilities, sdk.ModelDiscovery)
					p := &m.Providers[0]
					p.Operations = []sdk.ProviderOperation{tc.operation}
					p.Models = []sdk.Model{{ID: "free", Kind: tc.kind, Operations: p.Operations}}
				}
			})
			zero, delay, retries := 0, 20_000, 2
			config := &requestpolicy.Config{Defaults: requestpolicy.Options{
				BaseDelayMS: &zero, ShortWaitMS: &delay, MaxDelayMS: &delay, MaxRetries: &retries, MaxTotalRetries: &retries,
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			ctx = requestpolicy.WithConfig(ctx, config)
			budget := requestpolicy.FromContext(ctx)
			server := New()
			t.Cleanup(server.idle.stop)
			response := httptest.NewRecorder()
			var classifierErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				model := id + "/free"
				if tc.name == "classifier" {
					_, classifierErr = server.askClassifierWithContext(ctx, 25*time.Second, model, []string{"safe"}, before{}, false, "route this request")
					return
				}
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, strings.NewReader(fmt.Sprintf(tc.body, model)))
				request.RemoteAddr = "127.0.0.1:54321"
				request.Header.Set("Content-Type", "application/json")
				server.Front().ServeHTTP(response, request)
			}()
			// The reservation is spent before the wait starts. Cancel only
			// after observing it, and join the request on every exit.
			defer func() {
				cancel()
				<-done
			}()
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				if total, _ := budget.Counts(id); total > 0 {
					break
				}
				select {
				case <-done:
					t.Fatalf("request ended before reserving its wait: status=%d body=%s classifier=%v", response.Code, response.Body, classifierErr)
				case <-ctx.Done():
					t.Fatal("request did not reserve its wait")
				case <-ticker.C:
				}
			}
			cancel()
			<-done
			if sends.Load() != 1 {
				t.Fatalf("canceled request dispatched %d times", sends.Load())
			}
			if tc.name == "classifier" {
				if !errors.Is(classifierErr, context.Canceled) {
					t.Fatalf("classifier reported %v after the caller canceled", classifierErr)
				}
				return
			}
			if response.Header().Get("Retry-After") != "" || response.Header().Get("X-Should-Retry") != "" ||
				strings.Contains(response.Body.String(), "Upstream refused") {
				t.Errorf("cancellation sent a vendor refusal: %d %v %s", response.Code, response.Header(), response.Body)
			}
			route := lastRoute(server)
			if !route.Canceled || route.Status != usage.StatusCanceled || len(route.Tries) != 1 || route.Tries[0].Status != usage.StatusCanceled {
				t.Errorf("cancellation recorded the wrong route: %+v", route)
			}
			rows := usage.Load(time.Time{})
			if len(rows) != 1 || !rows[0].Canceled() || rows[0].Failed() || rows[0].ErrType != usage.CanceledErrType {
				t.Errorf("cancellation recorded the wrong usage: %+v", rows)
			}
		})
	}
}

func TestRequestDispositionAllUnavailableReturnsTimedRefusal(t *testing.T) {
	var mutex sync.Mutex
	var accounts []string
	id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		var input struct{ Account string }
		json.NewDecoder(request.Body).Decode(&input)
		mutex.Lock()
		accounts = append(accounts, input.Account)
		mutex.Unlock()
		json.NewEncoder(writer).Encode(policyFixtureRefusal("quota", "model", []any{map[string]any{"id": "free", "models": []string{"free"}, "resetAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)}}))
	})
	response := mediaFixtureCall(New().Front(), "POST", "/v1/chat/completions", `{"model":"`+id+`/free","messages":[{"role":"user","content":"all exhausted"}]}`)
	mutex.Lock()
	defer mutex.Unlock()
	if response.Code != 403 || strings.Join(accounts, ",") != "alice,bob" || response.Header().Get("Retry-After") == "" {
		t.Fatalf("status=%d accounts=%v headers=%v", response.Code, accounts, response.Header())
	}
}

func TestRequestDispositionAcceptedNeverSwitchesAccount(t *testing.T) {
	var mutex sync.Mutex
	var accounts []string
	id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		var input struct{ Account string }
		json.NewDecoder(request.Body).Decode(&input)
		mutex.Lock()
		accounts = append(accounts, input.Account)
		mutex.Unlock()
		result := policyFixtureRefusal("quota", "account", nil)
		result["accepted"] = true
		json.NewEncoder(writer).Encode(result)
	})
	response := mediaFixtureCall(New().Front(), "POST", "/v1/chat/completions", `{"model":"`+id+`/free","messages":[{"role":"user","content":"accepted"}]}`)
	mutex.Lock()
	defer mutex.Unlock()
	if response.Code != 409 || len(accounts) != 1 {
		t.Fatalf("status=%d accounts=%v body=%s", response.Code, accounts, response.Body)
	}
}

func TestFinalRefusalGroupCanLeaveSpentProvider(t *testing.T) {
	var first atomic.Int32
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		json.NewEncoder(w).Encode(policyFixtureRefusal("quota", "account", nil))
	})
	second := &scripted{replies: []reply{{200, "", chatOK}}}
	scriptedOn(t, "second", provider.Chat, second)
	if err := provider.SaveGroup(provider.Group{ID: "budget-group", Name: "Budget group", Members: []string{id + "/free", "second/m"}, Routing: "order"}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	current := settings.Load()
	current.RequestPolicy = &requestpolicy.Config{Providers: map[string]requestpolicy.Options{id: {MaxTotalRetries: &zero}}}
	if err := settings.Save(current); err != nil {
		t.Fatal(err)
	}
	response := requestPolicyFront(t, `{"model":"budget-group","messages":[{"role":"user","content":"hello"}]}`)
	if response.Code != 200 || first.Load() != 1 || second.n != 1 {
		t.Fatalf("status=%d sends=(%d,%d) body=%s", response.Code, first.Load(), second.n, response.Body.String())
	}
}

func TestCompletedSDKThinkingRefusalDoesNotChangeCompatibility(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var sends atomic.Int32
			const failure = `{"type":"error","error":{"type":"invalid_request_error","message":"thinking.type must be enabled"}}`
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				wire := failure
				if status == http.StatusOK {
					wire = "event: error\ndata: " + failure + "\n\n"
				}
				json.NewEncoder(w).Encode(map[string]any{"status": status, "wireBody": wire, "outcome": "accepted"})
			}, func(m *sdk.Manifest) {
				p := &m.Providers[0]
				p.Protocols = []protocolext.Protocol{"anthropic"}
				p.Models = []sdk.Model{{ID: "free", Protocols: p.Protocols}}
			})
			server := New()
			t.Cleanup(server.idle.stop)
			path := "/v1/messages"
			request := `{"model":"` + id + `/free","max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`
			if status == http.StatusOK {
				path = "/v1/chat/completions"
			}
			response := mediaFixtureCall(server.Front(), http.MethodPost, path, request)
			if response.Code != http.StatusConflict || sends.Load() != 1 {
				t.Fatalf("refusal status=%d sends=%d, response=%s", response.Code, sends.Load(), response.Body)
			}
			if !server.fits(id, thinkingNeeded("free"), provider.Anthropic) {
				t.Error("completed SDK refusal changed the model's thinking compatibility")
			}
		})
	}
}

func TestCompletedSDKRefusalDoesNotTeachForwardCompatibility(t *testing.T) {
	for _, fixture := range []struct {
		name   string
		status int
		body   string
	}{
		{"byte limit", http.StatusRequestEntityTooLarge, `{"error":{"message":"request body exceeds 1024 bytes"}}`},
		{"token field", http.StatusBadRequest, openAIRefusal},
		{"output limit", http.StatusBadRequest, `{"error":{"message":"max_tokens must be less than or equal to 4096"}}`},
		{"thinking budget", http.StatusBadRequest, hydrogenBudgetRefused},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var sends atomic.Int32
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				json.NewEncoder(w).Encode(map[string]any{"status": fixture.status, "wireBody": fixture.body, "outcome": "accepted"})
			})
			server := New()
			t.Cleanup(server.idle.stop)
			body := `{"model":"` + id + `/free","max_tokens":8192,"messages":[{"role":"user","content":"` + strings.Repeat("x", 4096) + `"}]}`
			if fixture.body == hydrogenBudgetRefused {
				body = `{"model":"` + id + `/free","messages":[{"role":"user","content":"hi"}],"extra_body":{"google":{"thinking_config":{"thinking_budget":8192}}}}`
			}
			reply := mediaFixtureCall(server.Front(), http.MethodPost, "/v1/chat/completions", body)
			if reply.Code != http.StatusConflict || sends.Load() != 1 {
				t.Fatalf("refusal status=%d sends=%d, response=%s", reply.Code, sends.Load(), reply.Body)
			}
			if got := server.outputCaps.of(id, "free"); got != 0 {
				t.Errorf("completed SDK refusal taught an output cap of %d", got)
			}
			if got := server.bodyCaps.of(id); got != 0 {
				t.Errorf("completed SDK refusal taught a body cap of %d", got)
			}
			if !server.fits(id, tokenFieldRefused+provider.MaxTokensField, provider.Chat) {
				t.Error("completed SDK refusal taught a different token field")
			}
			if !server.fits(id, budgetRefused("free"), provider.Chat) {
				t.Error("completed SDK refusal changed the model's thinking budget compatibility")
			}
		})
	}
}

func TestSDKSideModelsRetainTerminalOutcome(t *testing.T) {
	var sends atomic.Int32
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"status":   http.StatusServiceUnavailable,
			"wireBody": `{"error":{"message":"fixture is unavailable"}}`,
			"outcome":  "accepted",
		})
	}, func(m *sdk.Manifest) {
		p := &m.Providers[0]
		p.Protocols = []protocolext.Protocol{"chat", "anthropic"}
		p.Models = []sdk.Model{{ID: "free", Vision: true, Tools: true, Protocols: p.Protocols}}
	})
	server := New()
	t.Cleanup(server.idle.stop)
	t.Run("vision", func(t *testing.T) {
		_, _, err := server.describeWith(t.Context(), id+"/free", "data:image/png;base64,c2NyZWVu", "describe", "read")
		if !terminalExtensionError(err) || sends.Load() != 1 {
			t.Fatalf("description lost the terminal outcome: err=%v sends=%d", err, sends.Load())
		}
	})
	t.Run("search", func(t *testing.T) {
		before := sends.Load()
		_, _, err := server.searchWith(t.Context(), provider.Provider{ID: id}, "free", "local fixture query", "")
		if !terminalExtensionError(err) || sends.Load() != before+1 {
			t.Fatalf("search lost the terminal outcome: err=%v sends=%d (before %d)", err, sends.Load(), before)
		}
	})
}

func TestAcceptedSDKCompactionDeadlineUsesLocalSummary(t *testing.T) {
	var sends atomic.Int32
	accepted := make(chan string, 1)
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("accepted") == "1" {
			var input struct{ Operation string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}
			select {
			case accepted <- input.Operation:
			default:
				t.Error("accepted a second summary operation")
			}
			<-r.Context().Done()
			return
		}
		sends.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"waitForCancel": true,
			"prefix":        "data: {\"choices\":[{\"delta\":{\"content\":\"PARTIAL\"}}]}\n\n",
		})
	})
	withCompactWithin(t, time.Second)
	server := New()
	t.Cleanup(server.idle.stop)
	body := codexCompactOf(id+"/free", "late-sdk")
	key := compactKey([]byte(body))
	for range compactFailsMost - 1 {
		server.compactFails.failed(key, 502, "previous failure")
	}
	reply := mediaFixtureCall(server.Front(), http.MethodPost, "/v1/responses", body)
	if reply.Code != http.StatusOK || sends.Load() != 1 || reply.Header().Get("X-Should-Retry") != "" {
		t.Fatalf("status %d, sends %d: %s", reply.Code, sends.Load(), reply.Body)
	}
	sum := compactedText(t, reply.Body.String())
	if !strings.Contains(sum, "fix the login bug") || strings.Contains(sum, "PARTIAL") {
		t.Fatalf("expected local history, got %q", sum)
	}
	select {
	case op := <-accepted:
		record, err := extensionhost.Default().Store().Operation("fixture.policy", op)
		if err != nil || record.State != "uncertain" {
			t.Fatalf("receipt %q, error %v", record.State, err)
		}
	default:
		t.Fatal("operation never reached acceptance")
	}
	server.compactFails.failed(key, 502, "next failure")
	if _, held := server.compactFails.held(key, id+"/free"); held {
		t.Fatal("local summary did not clear previous failures")
	}
}

func TestAcceptedSDKCompactionAndEmbeddingsStopAsCanceled(t *testing.T) {
	ready := make(chan struct{}, 1)
	var sends atomic.Int32
	id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("accepted") == "1" {
			var input struct{ Operation string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}
			current, err := extensionhost.Default().Store().Operation("fixture.policy", input.Operation)
			if err != nil || current.State != "accepted" {
				t.Errorf("cancellation did not reach an accepted operation: %q, %v", current.State, err)
			}
			select {
			case ready <- struct{}{}:
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
			return
		}
		sends.Add(1)
		json.NewEncoder(w).Encode(map[string]bool{"waitForCancel": true})
	}, func(m *sdk.Manifest) {
		p := &m.Providers[0]
		p.Protocols = []protocolext.Protocol{"responses", "chat"}
		p.Operations = []sdk.ProviderOperation{sdk.OperationEmbeddings}
		p.Models = []sdk.Model{
			{ID: "summarizer", Protocols: []protocolext.Protocol{"responses"}},
			{ID: "vector", Kind: "embedding", Operations: []sdk.ProviderOperation{sdk.OperationEmbeddings}},
		}
	})
	server := New()
	t.Cleanup(server.idle.stop)
	front := server.Front()
	const key = "canceled-compaction"
	run := func(path, body string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			select {
			case <-ready:
				cancel()
			case <-ctx.Done():
			}
		}()
		response := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
		request.RemoteAddr = "127.0.0.1:54321"
		request.Header.Set("Content-Type", "application/json")
		front.ServeHTTP(response, request)
		<-joined
		if ctx.Err() != context.Canceled || response.Code == http.StatusConflict ||
			response.Header().Get("X-Should-Retry") != "" {
			t.Errorf("%s returned %d, headers %v, error %v after client cancel: %s",
				path, response.Code, response.Header(), ctx.Err(), response.Body)
		}
	}
	for range compactFailsMost {
		run("/v1/responses/compact", `{"model":"`+id+`/summarizer","prompt_cache_key":"`+key+`","input":"remember this"}`)
	}
	if _, held := server.compactFails.held(id+"/summarizer\x00"+key, "summarizer"); held {
		t.Error("canceled summaries made a conversation ineligible to compact")
	}
	run("/v1/embeddings", `{"model":"`+id+`/vector","input":"hello"}`)
	if route := lastRoute(server); route.Status != usage.StatusCanceled || !route.Canceled {
		t.Errorf("embedding route was not canceled: %+v", route)
	}
	var records []usage.Record
	usage.Visit(time.Time{}, func(record usage.Record) { records = append(records, record) })
	if len(records) != compactFailsMost+1 || sends.Load() != compactFailsMost+1 {
		t.Fatalf("dispatches=%d Usage rows=%d, want %d each", sends.Load(), len(records), compactFailsMost+1)
	}
	for _, record := range records {
		if !record.Canceled() || record.Failed() || record.ErrType != usage.CanceledErrType {
			t.Errorf("canceled SDK operation recorded as failure: %+v", record)
		}
	}
}

func TestCanceledSDKStreamKeepsUncertainReceipt(t *testing.T) {
	const prefix = `data: {"type":"message_start","message":{"id":"msg_fixture","model":"free"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial answer"}}

`
	for _, tc := range []struct {
		name, path, body string
		stream           bool
	}{
		{"translated stream", "/v1/responses", `{"model":"group/cancel","stream":true,"input":"hello"}`, true},
		{"translated whole", "/v1/responses", `{"model":"group/cancel","input":"hello"}`, false},
		{"relayed stream", "/v1/messages", `{"model":"group/cancel","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			ready := make(chan string, 1)
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("accepted") == "1" {
					var call struct{ Operation string }
					if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
						t.Error(err)
						return
					}
					ready <- call.Operation
					<-r.Context().Done()
					return
				}
				sends.Add(1)
				json.NewEncoder(w).Encode(map[string]any{"waitForCancel": true, "prefix": prefix})
			}, func(m *sdk.Manifest) {
				p := &m.Providers[0]
				p.Protocols = []protocolext.Protocol{"anthropic"}
				p.Models = []sdk.Model{{ID: "free", Protocols: p.Protocols}, {ID: "other", Protocols: p.Protocols}}
			})
			if err := provider.SaveGroup(provider.Group{ID: "cancel", Name: "Cancel", Routing: provider.Ordered, Members: []string{id + "/free", id + "/other"}}); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, tc.path, strings.NewReader(tc.body))
			request.RemoteAddr = "127.0.0.1:54321"
			request.Header.Set("Content-Type", "application/json")
			w := saidOn("partial answer")
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.Front().ServeHTTP(w, request)
			}()
			var operation string
			select {
			case operation = <-ready:
			case <-ctx.Done():
				<-done
				t.Fatal("worker did not start the reply")
			}
			if tc.stream {
				select {
				case <-w.said:
				case <-ctx.Done():
					<-done
					t.Fatalf("client did not see the partial reply: %s", w.Body)
				}
			}
			cancel()
			<-done
			route := lastRoute(server)
			if route.Status != usage.StatusCanceled || !route.Canceled || len(route.Tries) != 1 || sends.Load() != 1 || strings.Contains(w.Body.String(), "response.failed") || w.Header().Get("X-Should-Retry") != "" {
				t.Errorf("cancellation: route=%d canceled=%t attempts=%d sends=%d wire=%s", route.Status, route.Canceled, len(route.Tries), sends.Load(), w.Body)
			}
			entry, err := extensionhost.Default().Store().Operation("fixture.policy", operation)
			if err != nil || entry.State != "uncertain" {
				t.Errorf("interrupted stream receipt=%s error=%v", entry.State, err)
			}
			var records []usage.Record
			usage.Visit(time.Time{}, func(record usage.Record) { records = append(records, record) })
			if len(records) != 1 || !records[0].Canceled() || records[0].Failed() {
				t.Errorf("interrupted stream usage: %+v", records)
			}
		})
	}
}

func TestEmbeddingsFinalRefusalUsesGroupBudget(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		budget, status, sends int
	}{
		{"next member", 1, http.StatusOK, 2},
		{"budget exhausted", 0, http.StatusForbidden, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			id := installPolicyRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var call struct{ Model string }
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					t.Error(err)
					return
				}
				sends.Add(1)
				if call.Model == "first-vector" {
					json.NewEncoder(w).Encode(policyFixtureRefusal("quota", "model", nil))
					return
				}
				if call.Model != "next-vector" {
					t.Errorf("unexpected model %q", call.Model)
				}
				json.NewEncoder(w).Encode(map[string]any{})
			}, func(m *sdk.Manifest) {
				p := &m.Providers[0]
				p.Operations = []sdk.ProviderOperation{sdk.OperationEmbeddings}
				p.Models = []sdk.Model{{ID: "first-vector", Kind: "embedding"}, {ID: "next-vector", Kind: "embedding"}}
			})
			if err := provider.SaveGroup(provider.Group{ID: "vector-policy", Name: "Vector policy", Routing: provider.Ordered,
				Members: []string{id + "/first-vector", id + "/next-vector"}, Accounts: []string{id + "/alice"}}); err != nil {
				t.Fatal(err)
			}
			current := settings.Load()
			current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &tc.budget}}
			if err := settings.Save(current); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			response := mediaFixtureCall(server.Front(), http.MethodPost, "/v1/embeddings", `{"model":"group/vector-policy","input":"hello"}`)
			if response.Code != tc.status || int(sends.Load()) != tc.sends {
				t.Fatalf("response %d with %d dispatches, want %d with %d: %s", response.Code, sends.Load(), tc.status, tc.sends, response.Body)
			}
			routes := server.Trace(t.Context(), 0, 0).Routes
			if len(routes) != 1 || !routes[0].Done || len(routes[0].Tries) != tc.sends ||
				!routes[0].Tries[0].Done || routes[0].Tries[0].Status != http.StatusForbidden {
				t.Fatalf("the completed group route lost the first refusal: %+v", routes)
			}
		})
	}
}

func TestChatClassifierTerminalEffortStopsRouting(t *testing.T) {
	var intentCalls, effortCalls, targetCalls atomic.Int32
	id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		var input struct{ Body []byte }
		if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
			t.Error(err)
			http.Error(writer, "invalid fixture request", http.StatusBadRequest)
			return
		}
		if strings.Contains(string(input.Body), "Levels:") {
			effortCalls.Add(1)
			json.NewEncoder(writer).Encode(map[string]any{
				"wireBody": `{"error":{"message":"accepted effort failed"}}`,
				"status":   http.StatusServiceUnavailable,
				"outcome":  "accepted",
			})
			return
		}
		intentCalls.Add(1)
		io.WriteString(writer, `{"chatAnswer":"1"}`)
	})
	resetClassified(t)
	serveOn(t, "scope-target", "target", []string{"default", "chosen"}, withoutAnonymousFixtureProbe(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			targetCalls.Add(1)
		}
		writer.Header().Set("Content-Type", "application/json")
		io.WriteString(writer, chatOK)
	})))
	if err := provider.SaveGroup(provider.Group{ID: "intent", Name: "Intent", Routing: provider.Ordered,
		Members: []string{"scope-target/default", "scope-target/chosen"}, Classifier: id + "/free", Effort: provider.EffortAuto,
		Rules: []provider.Rule{{Use: "scope-target/chosen", Intent: "bug"}}}); err != nil {
		t.Fatal(err)
	}
	reply := requestPolicyFront(t, `{"model":"group/intent","reasoning_effort":"medium","messages":[{"role":"user","content":"fix this bug"}]}`)
	if intentCalls.Load() != 1 || effortCalls.Load() != 1 {
		t.Fatalf("intent and effort dispatched %d and %d times, want one each", intentCalls.Load(), effortCalls.Load())
	}
	if reply.Code != http.StatusConflict || reply.Header().Get("X-Should-Retry") != "false" ||
		reply.Header().Get("X-Magpie-Operation") == "" || targetCalls.Load() != 0 {
		t.Fatalf("terminal effort was discarded: target calls=%d status=%d headers=%v body=%s", targetCalls.Load(), reply.Code, reply.Header(), reply.Body)
	}
	rest := requestPolicyFront(t, `{"model":"group/intent","reasoning_effort":"medium","messages":[{"role":"user","content":"fix the next bug"}]}`)
	if rest.Code != http.StatusConflict || rest.Header().Get("X-Should-Retry") != "false" ||
		rest.Header().Get("X-Magpie-Operation") != "" || intentCalls.Load() != 1 || effortCalls.Load() != 1 || targetCalls.Load() != 0 {
		t.Fatalf("resting classifier replayed or exposed a prior receipt: status=%d headers=%v calls=%d/%d/%d",
			rest.Code, rest.Header(), intentCalls.Load(), effortCalls.Load(), targetCalls.Load())
	}
}

func TestChatClassifierLateAnswerPreservesTerminalRest(t *testing.T) {
	for _, outcome := range []string{"partial", "complete", "ordinary failure"} {
		t.Run(outcome, func(t *testing.T) {
			const terminalText = "fix the terminal bug"
			const lateText = "fix the late bug"
			var sdkCalls atomic.Int32
			parked, release := make(chan struct{}), make(chan struct{})
			var parkOnce sync.Once
			id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				var input struct{ Body []byte }
				if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
					t.Error(err)
					http.Error(writer, "invalid fixture request", http.StatusBadRequest)
					return
				}
				sdkCalls.Add(1)
				body := string(input.Body)
				effort := strings.Contains(body, "Levels:")
				if strings.Contains(body, terminalText) && effort {
					io.WriteString(writer, `{"wireBody":"{\"error\":{\"message\":\"accepted effort failed\"}}","status":503,"outcome":"accepted"}`)
					return
				}
				if strings.Contains(body, lateText) && (effort == (outcome != "ordinary failure")) {
					parkOnce.Do(func() { close(parked) })
					select {
					case <-release:
					case <-request.Context().Done():
						return
					}
					switch outcome {
					case "partial":
						io.WriteString(writer, `{"chatAnswer":"unknown"}`)
					case "ordinary failure":
						io.WriteString(writer, `{"notStartedStatus":400}`)
					default:
						io.WriteString(writer, `{"chatAnswer":"2"}`)
					}
					return
				}
				io.WriteString(writer, `{"chatAnswer":"1"}`)
			})
			resetClassified(t)
			classifierScopeTarget(t)
			if err := provider.SaveGroup(provider.Group{ID: "intent", Name: "Intent", Routing: provider.Ordered,
				Members: []string{"scope-target/default", "scope-target/chosen"}, Classifier: id + "/free", Effort: provider.EffortAuto,
				Rules: []provider.Rule{{Use: "scope-target/chosen", Intent: "bug"}}}); err != nil {
				t.Fatal(err)
			}
			noRetries := 0
			current := settings.Load()
			current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &noRetries}}
			if err := settings.Save(current); err != nil {
				t.Fatal(err)
			}
			server := New()
			t.Cleanup(server.idle.stop)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			send := func(session, text string) *httptest.ResponseRecorder {
				body, _ := json.Marshal(map[string]any{"model": "group/intent", "reasoning_effort": "medium",
					"messages": []map[string]string{{"role": "user", "content": text}}})
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body))).WithContext(ctx)
				request.RemoteAddr = "127.0.0.1:12345"
				request.Header.Set("X-Session-ID", session)
				reply := httptest.NewRecorder()
				server.Front().ServeHTTP(reply, request)
				return reply
			}
			late := make(chan *httptest.ResponseRecorder, 1)
			joined := make(chan struct{})
			go func() {
				defer close(joined)
				late <- send("late", lateText)
			}()
			defer func() {
				cancel()
				<-joined
			}()
			select {
			case <-parked:
			case <-ctx.Done():
				t.Fatal("the late classifier question did not reach the worker")
			}
			first := send("terminal", terminalText)
			if first.Code != http.StatusConflict || first.Header().Get("X-Should-Retry") != "false" ||
				first.Header().Get("X-Magpie-Operation") == "" {
				t.Fatalf("terminal classifier did not establish a receipt and stop: %d %v %s", first.Code, first.Header(), first.Body)
			}
			close(release)
			var finished *httptest.ResponseRecorder
			select {
			case finished = <-late:
			case <-ctx.Done():
				t.Fatal("the late classifier did not finish after release")
			}
			route := lastRoute(server)
			if finished.Code != http.StatusOK || route.Rule == nil || route.Rule.Classified == nil || sdkCalls.Load() != 4 {
				t.Fatalf("late fixture did not complete: %d %s rule=%+v SDK calls=%d", finished.Code, finished.Body, route.Rule, sdkCalls.Load())
			}
			classification := route.Rule.Classified
			switch outcome {
			case "partial":
				if classification.Intent != "bug" || classification.EffortError == "" || classification.Error != "" || !strings.Contains(finished.Body.String(), "chosen") {
					t.Fatalf("late partial intent was lost: %+v %s", classification, finished.Body)
				}
			case "complete":
				if classification.Intent != "bug" || classification.Effort == "" || classification.Error != "" || !strings.Contains(finished.Body.String(), "chosen") {
					t.Fatalf("late complete answer was lost: %+v %s", classification, finished.Body)
				}
			case "ordinary failure":
				if classification.Error == "" || classification.EffortError != "" || !strings.Contains(finished.Body.String(), "default") {
					t.Fatalf("late ordinary failure was lost: %+v %s", classification, finished.Body)
				}
			}
			rest := send("terminal-again", terminalText)
			if rest.Code != http.StatusConflict || rest.Header().Get("X-Should-Retry") != "false" ||
				rest.Header().Get("X-Magpie-Operation") != "" || sdkCalls.Load() != 4 ||
				!strings.Contains(rest.Body.String(), "not asked again") {
				t.Fatalf("late answer broke terminal rest: response=%d %v %s SDK calls=%d, want 4", rest.Code, rest.Header(), rest.Body, sdkCalls.Load())
			}
		})
	}
}

func TestDecisionClassifierFinalRefusal(t *testing.T) {
	for _, scenario := range []struct {
		name, class, scope            string
		cached, noEvidence, calibrate bool
		noRetries                     bool
		wantSecond                    int32
	}{
		{name: "request", class: "request-refusal", scope: "request"},
		{name: "unknown scope", class: "quota", scope: "unknown"},
		{name: "missing evidence", class: "quota", scope: "account", noEvidence: true},
		{name: "selected account", class: "quota", scope: "account", wantSecond: 1},
		{name: "cached window", class: "quota", scope: "model", cached: true},
		{name: "calibration refusal", class: "quota", scope: "account", calibrate: true, wantSecond: 2},
		{name: "calibration budget exhausted", class: "quota", scope: "account", calibrate: true, noRetries: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var first, second atomic.Int32
			id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
				var input struct{ Account string }
				json.NewDecoder(request.Body).Decode(&input)
				if input.Account == "bob" {
					second.Add(1)
					io.WriteString(writer, `{}`)
					return
				}
				first.Add(1)
				var windows []any
				if scenario.cached {
					windows = []any{map[string]any{"id": "quota", "models": []string{"free"}, "resetAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)}}
				}
				refusal := policyFixtureRefusal(scenario.class, scenario.scope, windows)
				if scenario.noEvidence {
					delete(refusal["refusal"].(map[string]any), "evidence")
				}
				json.NewEncoder(writer).Encode(refusal)
			}, func(manifest *sdk.Manifest) {
				manifest.Contract.Capabilities = append(manifest.Contract.Capabilities, sdk.ModelDiscovery)
				descriptor := &manifest.Providers[0]
				descriptor.Operations = []sdk.ProviderOperation{"systemone"}
				descriptor.Models = []sdk.Model{{ID: "free", Kind: "decision", Operations: descriptor.Operations}}
			})
			if scenario.cached {
				if err := extensionhost.Default().Store().DeleteAccount("fixture.policy", "vendor", "bob", 1); err != nil {
					t.Fatal(err)
				}
				provider.Changed()
			}
			server := New()
			t.Cleanup(server.idle.stop)
			intents := []string{"safe"}
			if scenario.calibrate {
				intents = append(intents, "unsafe")
			}
			if scenario.noRetries {
				zero := 0
				current := settings.Load()
				current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{MaxTotalRetries: &zero}}
				if err := settings.Save(current); err != nil {
					t.Fatal(err)
				}
			}
			classify := func() error {
				_, err := server.askClassifier(id+"/free", intents, before{}, false, "route this request")
				return err
			}
			err := classify()
			if (err == nil) != (scenario.wantSecond > 0) || first.Load() != 1 || second.Load() != scenario.wantSecond {
				t.Fatalf("classifier failure=%v, sends=(%d,%d)", err, first.Load(), second.Load())
			}
			observed := usage.UpstreamFailure{Status: http.StatusForbidden, Code: "denied"}
			records := decisionUsageRecords(t)
			wantCount := 1 + int(scenario.wantSecond)
			if len(records) != wantCount || records[0].Status != http.StatusForbidden || records[0].Input != 0 ||
				records[0].Rejected || records[0].UpstreamFailure != observed {
				t.Fatalf("fresh refusal lost its ledger entry: %+v", records)
			}
			calls := server.Recent()
			if len(calls) != wantCount || calls[len(calls)-1].UpstreamFailure != observed {
				t.Fatalf("fresh refusal lost its upstream observation: %+v", calls)
			}
			if scenario.cached {
				if err := classify(); err == nil || first.Load() != 1 || second.Load() != 0 {
					t.Fatalf("cached refusal sent another request: err=%v sends=(%d,%d)", err, first.Load(), second.Load())
				}
				records := decisionUsageRecords(t)
				if len(records) != 2 || !records[1].Rejected || records[1].Status != http.StatusForbidden ||
					records[1].UpstreamFailure != (usage.UpstreamFailure{}) || len(server.Recent()) != 1 {
					t.Fatalf("cached refusal recorded as an upstream send: %+v", records)
				}
			}
		})
	}
}
