package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestAgentPortalIngress(t *testing.T) {
	const address = "http://127.0.0.1:3425"
	const rpc = "/exa.api_server_pb.ApiServerService/GetCliModelConfigs"
	endpoint, err := AgentPortalEndpoint(address, "devin-native")
	if err != nil || endpoint != address+"/agent/devin-native/native" {
		t.Fatalf("unexpected portal endpoint %q: %v", endpoint, err)
	}
	t.Setenv("MAGPIE_TRUST_PROXY", "true")
	for name, change := range map[string]func(*http.Request){
		"direct":         nil,
		"foreign host":   func(r *http.Request) { r.Host = "example.com:3425" },
		"foreign port":   func(r *http.Request) { r.Host = "127.0.0.1:9999" },
		"remote":         func(r *http.Request) { r.RemoteAddr = "192.0.2.1:4100" },
		"origin":         func(r *http.Request) { r.Header.Set("Origin", "null") },
		"forwarded":      func(r *http.Request) { r.Header.Set("Forwarded", "for=127.0.0.1") },
		"cloudflared":    func(r *http.Request) { r.Header.Set("Cf-Connecting-IP", "192.0.2.1") },
		"client IP":      func(r *http.Request) { r.Header.Set("True-Client-IP", "192.0.2.1") },
		"tailscale":      func(r *http.Request) { r.Header["tailscale-user-login"] = []string{""} },
		"forwarded port": func(r *http.Request) { r.Header.Set("X-Forwarded-Port", "3425") },
		"query":          func(r *http.Request) { r.URL.ForceQuery = true },
		"escape":         func(r *http.Request) { r.URL.RawPath = "/agent/devin-native/native/%65xa" },
		"get":            func(r *http.Request) { r.Method = http.MethodGet },
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/agent/devin-native/native"+rpc, nil)
			request.Host, request.RemoteAddr = "127.0.0.1:3425", "127.0.0.1:4100"
			if change != nil {
				change(request)
			}
			id, resource, found := agentPortalPath(request.URL.Path)
			if !found || id != "devin-native" || resource != rpc {
				t.Fatal("did not isolate native RPC path")
			}
			if got := agentPortalRequest(request, address, id, resource); got != (change == nil) {
				t.Fatalf("admission = %v", got)
			}
		})
	}
	if _, _, found := agentPortalPath("/agent/devin-native" + rpc); found {
		t.Fatal("backend native dispatch was captured by the front portal")
	}
}

func TestAgentPortalProxyRequiresCurrentComponentProof(t *testing.T) {
	endpoint, _ := url.Parse("http://127.0.0.1:43333")
	for _, instance := range []string{"current", "recycled"} {
		t.Run(instance, func(t *testing.T) {
			target := AgentPortalTarget{
				Endpoint: extension.WindowServiceTarget{Instance: "current", Component: "devin-cli-portal", ConfigVersion: "2"},
				Check:    func() error { return nil },
			}
			proxy := agentPortalProxy(endpoint, target)
			proxy.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				raw, err := io.ReadAll(request.Body)
				if err != nil || string(raw) != "native body" || request.URL.Host != endpoint.Host || request.URL.Path != "/exa.Service/Method" ||
					request.Header.Get("Authorization") != "Bearer stock" || request.Header.Get("X-Internal-Key") != "" ||
					request.Header.Get("X-Forwarded-For") != "" {
					t.Fatalf("unexpected private HTTP request: %v %v", request.URL, request.Header)
				}
				return &http.Response{StatusCode: 200, Header: sdk.ModuleContext{
					Instance: instance, Component: "devin-cli-portal", Config: sdk.ConfigSnapshot{Version: "2"},
				}.HTTPHeaders(), Body: io.NopCloser(strings.NewReader("native reply"))}, nil
			})
			request := httptest.NewRequest(http.MethodPost, "/exa.Service/Method", strings.NewReader("native body"))
			request.Header.Set("Authorization", "Bearer stock")
			request.Header.Set("X-Internal-Key", "untrusted")
			writer := httptest.NewRecorder()
			proxy.ServeHTTP(writer, request)
			if instance == "current" {
				if writer.Code != 200 || writer.Body.String() != "native reply" || writer.Header().Get(sdk.HeaderComponentInstance) != "" {
					t.Fatalf("current component reply was mishandled: %d %s", writer.Code, writer.Body)
				}
			} else if writer.Code != http.StatusBadGateway || strings.Contains(writer.Body.String(), "native reply") {
				t.Fatalf("recycled endpoint released an unproven reply: %d %s", writer.Code, writer.Body)
			}
		})
	}
}
