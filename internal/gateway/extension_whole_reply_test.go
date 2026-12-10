package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	extensionhost "github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

// installMessagesWorker installs the extension worker as a provider whose
// model is served on the Messages API alone, as ZCode's plugin serves its
// models, and returns its provider id.
func installMessagesWorker(t *testing.T) string {
	t.Helper()
	fresh(t)
	t.Setenv("MAGPIE_NO_ACCOUNTS", "")
	t.Setenv("MAGPIE_ADDR", "")
	directory := t.TempDir()
	buildExtensionGatewayWorker(t, directory)
	manifest := extensionGatewayManifest()
	manifest.Providers[0].Protocols = []protocolext.Protocol{"messages"}
	manifest.Providers[0].Models[0].Protocols = []protocolext.Protocol{"messages"}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, sdk.ManifestFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	manager := extensionhost.Default()
	t.Cleanup(func() { closeSDKGatewayHook(t, manager) })
	if _, err := manager.Install(t.Context(), directory); err != nil {
		t.Fatal(err)
	}
	provider.Changed()
	return provider.ExtensionProviderID(manifest.ID, manifest.Providers[0].ID)
}

// A translation asks a plugin for a stream. The plugin's vendor may answer
// with one whole reply, which the plugin publishes as it came and reports
// the operation completed: the client has it, whole or streamed as it
// asked. It ended 409 "extension operation accepted" — the translation
// failed the reply as "did not stream", and the execution fence stopped the
// request there — where the same plugin relaying its vendor's stream
// answered 200.
// A 200 body that is no reply of the protocol's still ends 409 there.
func TestExtensionWholeReplyReachesTheClient(t *testing.T) {
	for _, c := range []struct {
		name   string
		vendor string // what the plugin's vendor answers
		stream bool   // the client asks for a stream
		status int    // what the client is answered
	}{
		{"streamed reply", "hi", false, http.StatusOK},
		{"whole reply", "whole reply", false, http.StatusOK},
		{"whole reply, client streaming", "whole reply", true, http.StatusOK},
		// No reply of the protocol's fails as it did, at the execution fence.
		{"a body that is no reply", "not a reply", false, http.StatusConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := installMessagesWorker(t)
			body := `{"model":"` + id + `/m1","stream":` + strconv.FormatBool(c.stream) + `,"input":"` + c.vendor + `"}`
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			request.RemoteAddr = "127.0.0.1:12345"
			reply := httptest.NewRecorder()
			server := New()
			t.Cleanup(server.idle.stop)
			server.Front().ServeHTTP(reply, request)
			if reply.Code != c.status {
				t.Fatalf("the plugin's completed reply was not given to the client: status=%d headers=%v body=%s",
					reply.Code, reply.Header(), reply.Body)
			}
			if c.status != http.StatusOK {
				if !strings.Contains(reply.Body.String(), "extension operation accepted") ||
					reply.Header().Get("X-Should-Retry") != "false" {
					t.Fatalf("a body that is no reply did not end at the fence: headers=%v body=%s", reply.Header(), reply.Body)
				}
				return
			}
			if c.stream {
				if !strings.HasPrefix(reply.Header().Get("Content-Type"), "text/event-stream") ||
					!strings.Contains(reply.Body.String(), `"delta":"sdk messages answer"`) ||
					!strings.Contains(reply.Body.String(), "event: response.completed") {
					t.Fatalf("the stream is not the plugin's reply: %s", reply.Body)
				}
			} else {
				var response struct {
					Status string `json:"status"`
					Output []struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"output"`
				}
				if err := json.Unmarshal(reply.Body.Bytes(), &response); err != nil || response.Status != "completed" ||
					len(response.Output) != 1 || len(response.Output[0].Content) != 1 || response.Output[0].Content[0].Text != "sdk messages answer" {
					t.Fatalf("the reply is not the plugin's: %s (%v)", reply.Body, err)
				}
			}
		})
	}
}
