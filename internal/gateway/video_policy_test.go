package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/requestpolicy"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
	sdk "github.com/yetone/magpie/pkg/extension"
	"github.com/yetone/magpie/pkg/protocolext"
)

func videoPolicyManifest(manifest *sdk.Manifest) {
	p := &manifest.Providers[0]
	p.Operations = []sdk.ProviderOperation{sdk.OperationVideoCreate, sdk.OperationVideoGet, sdk.OperationVideoContent}
	p.Models = []sdk.Model{{ID: "fixture-movie", Kind: "video", OutputModalities: []string{"video"}, Protocols: []protocolext.Protocol{"chat"}}}
}

func saveVideoPolicyDefaults(t *testing.T, shortWaitMS, maxDelayMS, maxRetries, maxTotalRetries int) {
	t.Helper()
	zero := 0
	current := settings.Load()
	current.RequestPolicy = &requestpolicy.Config{Defaults: requestpolicy.Options{
		BaseDelayMS:     &zero,
		ShortWaitMS:     &shortWaitMS,
		MaxDelayMS:      &maxDelayMS,
		MaxRetries:      &maxRetries,
		MaxTotalRetries: &maxTotalRetries,
	}}
	if err := settings.Save(current); err != nil {
		t.Fatal(err)
	}
}

func videoFixtureCall(ctx context.Context, handler http.Handler, secret, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(body)).WithContext(ctx)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header.Set("Content-Type", "application/json")
	if secret != "" {
		request.Header.Set("Authorization", "Bearer "+secret)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func assertVideoAccount(t *testing.T, body []byte, wantAccount string) {
	t.Helper()
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.ID == "" {
		t.Fatalf("video response missing id: err=%v body=%s", err, body)
	}
	owner, vendorID, _, err := videoMaker(created.ID)
	if err != nil {
		t.Fatalf("videoMaker(%q): %v", created.ID, err)
	}
	scope, ok := owner.ExtensionScope()
	if !ok || theirVideoID(vendorID) != "fixture" || scope.Account != wantAccount {
		t.Fatalf("video %q resolved to vendor=%q scope=%+v ok=%v, want account %q", created.ID, theirVideoID(vendorID), scope, ok, wantAccount)
	}
}

func backupVideoPosts(backup *openAIVideos) int {
	count := 0
	for _, entry := range backup.log() {
		if strings.HasPrefix(entry, "POST /v1/videos ") {
			count++
		}
	}
	return count
}

func TestVideoActionWaitMatchesSelectionAndConsumesSinglePermit(t *testing.T) {
	t.Run("single retry consumes reserved permit", func(t *testing.T) {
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
				reset = first.Add(80 * time.Millisecond)
			} else {
				second = time.Now()
			}
			deadline := reset
			mutex.Unlock()
			if number == 1 {
				json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
				return
			}
			io.WriteString(writer, `{}`)
		}, videoPolicyManifest)
		saveVideoPolicyDefaults(t, 500, 1000, 1, 1)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"`+id+`/fixture-movie","prompt":"single permit"}`)
		mutex.Lock()
		got := slices.Clone(accounts)
		elapsed := second.Sub(first)
		minimum := reset.Sub(first)
		waited := !second.Before(reset)
		mutex.Unlock()
		if response.Code != http.StatusOK || !slices.Equal(got, []string{"alice", "alice"}) || !waited {
			t.Fatalf("status=%d accounts=%v elapsed=%v minimum=%v body=%s", response.Code, got, elapsed, minimum, response.Body)
		}
		assertVideoAccount(t, response.Body.Bytes(), "alice")
	})

	t.Run("maxRetries cap enforced", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			mutex.Unlock()
			deadline := time.Now().Add(30 * time.Millisecond)
			json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
				[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
		}, videoPolicyManifest)
		saveVideoPolicyDefaults(t, 500, 1000, 1, 4)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"`+id+`/fixture-movie","prompt":"max retries"}`)
		mutex.Lock()
		got := slices.Clone(accounts)
		mutex.Unlock()
		if response.Code != http.StatusTooManyRequests || response.Header().Get("X-Should-Retry") != "false" || !slices.Equal(got, []string{"alice", "alice"}) {
			t.Fatalf("status=%d header=%q accounts=%v body=%s", response.Code, response.Header().Get("X-Should-Retry"), got, response.Body)
		}
	})
}

func TestVideoActionWaitKeepsSelectedAccount(t *testing.T) {
	t.Run("after skipped 404 key", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		var bobCalls int
		var bobFirst, bobSecond, reset time.Time
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			if input.Account == "bob" {
				bobCalls++
				if bobCalls == 1 {
					bobFirst = time.Now()
					reset = bobFirst.Add(80 * time.Millisecond)
				} else {
					bobSecond = time.Now()
				}
			}
			call := bobCalls
			deadline := reset
			mutex.Unlock()
			if input.Account == "alice" {
				json.NewEncoder(writer).Encode(map[string]any{
					"wireBody": `{"error":{"message":"Model \"fixture-movie\" is not supported by any configured account in this group","type":"invalid_request_error"}}`,
					"status":   http.StatusNotFound,
					"outcome":  "not-started",
				})
				return
			}
			if call == 1 {
				json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
				return
			}
			io.WriteString(writer, `{}`)
		}, videoPolicyManifest)
		saveVideoPolicyDefaults(t, 500, 1000, 1, 2)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"`+id+`/fixture-movie","prompt":"skipped key"}`)
		mutex.Lock()
		got := slices.Clone(accounts)
		elapsed := bobSecond.Sub(bobFirst)
		minimum := reset.Sub(bobFirst)
		waited := !bobSecond.Before(reset)
		mutex.Unlock()
		if response.Code != http.StatusOK || !slices.Equal(got, []string{"alice", "bob", "bob"}) || !waited {
			t.Fatalf("status=%d accounts=%v elapsed=%v minimum=%v body=%s", response.Code, got, elapsed, minimum, response.Body)
		}
		assertVideoAccount(t, response.Body.Bytes(), "bob")
	})

	t.Run("rotate routing stays on reserved account", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			number := len(accounts)
			mutex.Unlock()
			if number == 1 {
				deadline := time.Now().Add(80 * time.Millisecond)
				json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
				return
			}
			io.WriteString(writer, `{}`)
		}, videoPolicyManifest)
		if err := provider.SetRouting(id, provider.Rotate); err != nil {
			t.Fatal(err)
		}
		saveVideoPolicyDefaults(t, 500, 1000, 1, 1)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"`+id+`/fixture-movie","prompt":"rotate pin"}`)
		mutex.Lock()
		got := slices.Clone(accounts)
		mutex.Unlock()
		if response.Code != http.StatusOK || len(got) != 2 || got[0] != got[1] {
			t.Fatalf("status=%d accounts=%v body=%s", response.Code, got, response.Body)
		}
		assertVideoAccount(t, response.Body.Bytes(), got[0])
	})
}

func TestVideoActionWaitCancelStopsRetryAndFallback(t *testing.T) {
	var mutex sync.Mutex
	var accounts []string
	var once sync.Once
	refused := make(chan struct{})
	id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
		var input struct{ Account string }
		json.NewDecoder(request.Body).Decode(&input)
		mutex.Lock()
		accounts = append(accounts, input.Account)
		mutex.Unlock()
		deadline := time.Now().Add(2 * time.Second)
		json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
			[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
		once.Do(func() { close(refused) })
	}, videoPolicyManifest)
	backup := newOpenAIVideos(t)
	saveFetched(t, provider.Provider{ID: "backup", Name: "Backup", Chat: backup.URL + "/v1", Key: "sk-backup"})
	if err := provider.SaveGroup(provider.Group{ID: "video-cancel", Name: "Video cancel", Routing: provider.Ordered,
		Members: []string{id + "/fixture-movie", "backup/vid-1"}}); err != nil {
		t.Fatal(err)
	}
	saveVideoPolicyDefaults(t, 5000, 5000, 1, 2)
	server := New()
	t.Cleanup(server.idle.stop)
	reqCtx, cancel := context.WithCancel(t.Context())
	done := make(chan *httptest.ResponseRecorder, 1)
	joined := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(joined)
		done <- videoFixtureCall(reqCtx, server.Front(), "", `{"model":"group/video-cancel","prompt":"cancel wait"}`)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("canceled video request did not join during cleanup")
		}
	})
	select {
	case <-refused:
	case <-time.After(5 * time.Second):
		t.Fatal("initial video attempt did not reach refusal")
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	var response *httptest.ResponseRecorder
	select {
	case response = <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("cancel did not interrupt wait promptly after %v", time.Since(started))
	}
	mutex.Lock()
	got := slices.Clone(accounts)
	mutex.Unlock()
	backupPosts := backupVideoPosts(backup)
	if response.Code != usage.StatusCanceled || response.Header().Get("X-Should-Retry") != "" || !slices.Equal(got, []string{"alice"}) || backupPosts != 0 {
		t.Fatalf("status=%d retryHeader=%q accounts=%v backupPosts=%d body=%s", response.Code, response.Header().Get("X-Should-Retry"), got, backupPosts, response.Body)
	}
	rows := usage.Load(time.Time{})
	if len(rows) != 1 || rows[0].Status != usage.StatusCanceled || !rows[0].Canceled() || rows[0].Failed() {
		t.Fatalf("canceled wait recorded unexpected usage: %+v", rows)
	}
}

func TestVideoActionNextGroupFallbackAndGatewayKeyHolds(t *testing.T) {
	t.Run("long wait falls back to next group member", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			mutex.Unlock()
			deadline := time.Now().Add(2 * time.Hour)
			json.NewEncoder(writer).Encode(policyFixtureRefusal("quota", "model",
				[]any{map[string]any{"id": "movie", "models": []string{"fixture-movie"}, "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
		}, videoPolicyManifest)
		backup := newOpenAIVideos(t)
		saveFetched(t, provider.Provider{ID: "backup", Name: "Backup", Chat: backup.URL + "/v1", Key: "sk-backup"})
		if err := provider.SaveGroup(provider.Group{ID: "video-fallback", Name: "Video fallback", Routing: provider.Ordered,
			Members: []string{id + "/fixture-movie", "backup/vid-1"}}); err != nil {
			t.Fatal(err)
		}
		saveVideoPolicyDefaults(t, 100, 100, 1, 2)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"group/video-fallback","prompt":"long wait"}`)
		var created struct {
			ID string `json:"id"`
		}
		json.Unmarshal(response.Body.Bytes(), &created)
		mutex.Lock()
		got := slices.Clone(accounts)
		mutex.Unlock()
		backupPosts := backupVideoPosts(backup)
		if response.Code != http.StatusOK || !strings.HasPrefix(created.ID, "video_backup.") || !slices.Equal(got, []string{"alice"}) || backupPosts != 1 {
			t.Fatalf("status=%d id=%q accounts=%v backupPosts=%d body=%s", response.Code, created.ID, got, backupPosts, response.Body)
		}
	})

	t.Run("wait then long refusal clears pin for next group member", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			number := len(accounts)
			mutex.Unlock()
			if number == 1 {
				deadline := time.Now().Add(40 * time.Millisecond)
				json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
				return
			}
			deadline := time.Now().Add(2 * time.Hour)
			json.NewEncoder(writer).Encode(policyFixtureRefusal("quota", "model",
				[]any{map[string]any{"id": "movie", "models": []string{"fixture-movie"}, "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
		}, videoPolicyManifest)
		backup := newOpenAIVideos(t)
		saveFetched(t, provider.Provider{ID: "backup", Name: "Backup", Chat: backup.URL + "/v1", Key: "sk-backup"})
		if err := provider.SaveGroup(provider.Group{ID: "video-wait-fallback", Name: "Video wait fallback", Routing: provider.Ordered,
			Members: []string{id + "/fixture-movie", "backup/vid-1"}}); err != nil {
			t.Fatal(err)
		}
		saveVideoPolicyDefaults(t, 500, 500, 1, 2)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), "", `{"model":"group/video-wait-fallback","prompt":"wait then fallback"}`)
		var created struct {
			ID string `json:"id"`
		}
		json.Unmarshal(response.Body.Bytes(), &created)
		mutex.Lock()
		got := slices.Clone(accounts)
		mutex.Unlock()
		backupPosts := backupVideoPosts(backup)
		if response.Code != http.StatusOK || !strings.HasPrefix(created.ID, "video_backup.") || !slices.Equal(got, []string{"alice", "alice"}) || backupPosts != 1 {
			t.Fatalf("status=%d id=%q accounts=%v backupPosts=%d body=%s", response.Code, created.ID, got, backupPosts, response.Body)
		}
	})

	t.Run("gateway key account hold enforces 403 and pins allowed account", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			number := len(accounts)
			mutex.Unlock()
			if number == 1 {
				deadline := time.Now().Add(40 * time.Millisecond)
				json.NewEncoder(writer).Encode(policyFixtureRefusal("transient-rate", "account",
					[]any{map[string]any{"id": "pace", "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
				return
			}
			io.WriteString(writer, `{}`)
		}, videoPolicyManifest)
		keys, secrets := newCaller(t, "BobOnly", "Disallowed")
		if _, err := access.Update("accounts-key", access.Change{Key: keys[0].ID, Accounts: []string{id + "/bob"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := access.Update("accounts-key", access.Change{Key: keys[1].ID, Accounts: []string{id + "/!alice", id + "/!bob"}}); err != nil {
			t.Fatal(err)
		}
		saveVideoPolicyDefaults(t, 500, 500, 1, 1)
		server := New()
		t.Cleanup(server.idle.stop)
		handler := server.Front()

		denied := videoFixtureCall(t.Context(), handler, secrets[1], `{"model":"`+id+`/fixture-movie","prompt":"disallowed key"}`)
		mutex.Lock()
		afterDenied := slices.Clone(accounts)
		mutex.Unlock()
		if denied.Code != http.StatusForbidden || len(afterDenied) != 0 {
			t.Fatalf("disallowed key: status=%d accounts=%v body=%s", denied.Code, afterDenied, denied.Body)
		}

		allowed := videoFixtureCall(t.Context(), handler, secrets[0], `{"model":"`+id+`/fixture-movie","prompt":"allowed bob wait"}`)
		mutex.Lock()
		afterAllowed := slices.Clone(accounts)
		mutex.Unlock()
		if allowed.Code != http.StatusOK || !slices.Equal(afterAllowed, []string{"bob", "bob"}) {
			t.Fatalf("allowed key wait: status=%d accounts=%v body=%s", allowed.Code, afterAllowed, allowed.Body)
		}
		assertVideoAccount(t, allowed.Body.Bytes(), "bob")
	})

	t.Run("gateway key account hold blocks fallback to disallowed group member", func(t *testing.T) {
		var mutex sync.Mutex
		var accounts []string
		id := installPolicyRouteFixture(t, func(writer http.ResponseWriter, request *http.Request) {
			var input struct{ Account string }
			json.NewDecoder(request.Body).Decode(&input)
			mutex.Lock()
			accounts = append(accounts, input.Account)
			mutex.Unlock()
			deadline := time.Now().Add(2 * time.Hour)
			json.NewEncoder(writer).Encode(policyFixtureRefusal("quota", "model",
				[]any{map[string]any{"id": "movie", "models": []string{"fixture-movie"}, "resetAt": deadline.UTC().Format(time.RFC3339Nano)}}, http.StatusTooManyRequests))
		}, videoPolicyManifest)
		backup := newOpenAIVideos(t)
		saveFetched(t, provider.Provider{ID: "backup", Name: "Backup", Chat: backup.URL + "/v1", Key: "sk-backup"})
		if err := provider.SaveGroup(provider.Group{ID: "video-held-fallback", Name: "Video held fallback", Routing: provider.Ordered,
			Members: []string{id + "/fixture-movie", "backup/vid-1"}}); err != nil {
			t.Fatal(err)
		}
		keys, secrets := newCaller(t, "BobOnly")
		if _, err := access.Update("models-key", access.Change{Key: keys[0].ID, Models: []string{"group/video-held-fallback"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := access.Update("accounts-key", access.Change{Key: keys[0].ID, Accounts: []string{id + "/bob", "backup/!" + provider.KeyID("sk-backup")}}); err != nil {
			t.Fatal(err)
		}
		saveVideoPolicyDefaults(t, 100, 100, 1, 2)
		server := New()
		t.Cleanup(server.idle.stop)
		response := videoFixtureCall(t.Context(), server.Front(), secrets[0], `{"model":"group/video-held-fallback","prompt":"held fallback"}`)
		mutex.Lock()
		got := slices.Clone(accounts)
		mutex.Unlock()
		backupPosts := backupVideoPosts(backup)
		if response.Code != http.StatusForbidden || !slices.Equal(got, []string{"bob"}) || backupPosts != 0 {
			t.Fatalf("held group fallback: status=%d accounts=%v backupPosts=%d body=%s", response.Code, got, backupPosts, response.Body)
		}
	})
}
