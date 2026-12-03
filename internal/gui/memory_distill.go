package gui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/memdistill"
	"github.com/yetone/magpie/internal/memory"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

var linkedDistillation = memdistill.Bind(distillAuto, distillComplete)

// distillView is the Memory tab's "learn from conversations" row: the
// switch, the model picked and the automatic one, the models to pick
// from, the last run, and whether one is going.
type distillView struct {
	sdk.MemoryDistillationStatus
	Auto       string     `json:"auto"`
	Models     []modelRef `json:"models"`
	CanRunHere bool       `json:"canRunHere"`
	// Efforts are the reasoning levels of the model in use (picked or
	// automatic), weakest first, none when they aren't known; EffortNow
	// the picked Effort fitted to them
	Efforts   []string `json:"efforts,omitempty"`
	EffortNow string   `json:"effortNow,omitempty"`
}

func readDistill(service sdk.MemoryDistillationService) (*distillView, error) {
	status, err := service.Status()
	if err != nil {
		return nil, err
	}
	status.Tidied = nil // the grouping history is for the nightly tidy
	v := &distillView{MemoryDistillationStatus: status, Auto: distillAuto(), CanRunHere: served.Load() != nil}
	inUse := status.Model
	if inUse == "" {
		inUse = v.Auto
	}
	if inUse != "" {
		v.Efforts, v.EffortNow = gateway.ModelEfforts(inUse), gateway.SideEffort(inUse, status.Effort)
	}
	v.Models = servedModels()
	return v, nil
}

// servedModels are the models a side job can be sent to through the
// gateway: a ready subscription's (not one that only decides) and each
// routing group's, the group named in place of a provider; each
// provider's the newest first (elis_pina on X)
func servedModels() []modelRef {
	ms := []modelRef{}
	for _, e := range provider.NewestFirst(provider.Served()) {
		if e.Group != "" || e.Provider.Ready() && !e.Provider.DecideOnly() {
			m := modelRef{ID: e.ID, Name: e.Name, Provider: e.Provider.ID, PName: e.Provider.Name, Icon: e.Provider.Icon, Context: e.Context}
			if e.Group != "" {
				m.Provider, m.PName, m.Icons = "", e.Group, e.Icons
			}
			ms = append(ms, m)
		}
	}
	shownRefs(settings.Shared(), ms)
	return ms
}

// distillAuto is the model conversations are read with when none is
// picked: the small model magpie picks to describe images, one of the
// user's own subscriptions first (gateway.AutoVision).
func distillAuto() string { return gateway.AutoVision() }

// distillComplete sends one request through the gateway this process
// serves, as any agent's goes: routed, masked and counted, under the
// memory agent's name, asked to reason at effort when one is picked,
// otherwise at the least the model supports, with room for its thinking
// (gateway.WithSideEffort; RealZeroP27 on X, #6731).
func distillComplete(ctx context.Context, model, effort, system, user string) (string, error) {
	return completeVia(served.Load(), ctx, model, effort, system, user)
}

// completeThrough is distillComplete through the gateway gw gives at
// each request: `magpie serve`'s own, which isn't served.
func completeThrough(gw func() *gateway.Server) memdistill.Complete {
	return func(ctx context.Context, model, effort, system, user string) (string, error) {
		return completeVia(gw(), ctx, model, effort, system, user)
	}
}

const (
	distillReplyLimit      = 4096
	distillRetryReplyLimit = 8192
)

// retryAfterUnknownLength is the reply budget for a model whose reasoning
// levels aren't known when its first attempt stops at the reply limit
// without text. The second attempt leaves room for default reasoning above
// the usual answer budget; 0 means no retry.
func retryAfterUnknownLength(stopReason, text string, unknownLevels bool, attempt int) int {
	if attempt == 0 && unknownLevels && stopReason == "max_tokens" && strings.TrimSpace(text) == "" {
		return distillRetryReplyLimit
	}
	return 0
}

func completeVia(gw *gateway.Server, ctx context.Context, model, effort, system, user string) (string, error) {
	return completeAs(gw, memdistill.Agent, ctx, model, effort, system, user)
}

// completeAs is completeVia sent as agent: memdistill.Agent for memory's
// work, gateway.OwnAgent for magpie's other own asks.
func completeAs(gw *gateway.Server, agent string, ctx context.Context, model, effort, system, user string) (string, error) {
	if gw == nil {
		return "", errors.New("the gateway isn't served by this magpie")
	}
	unknownLevels := false
	if effort == "" {
		effort = gateway.SideEffort(model, "none")
		unknownLevels = len(gateway.ModelEfforts(model)) == 0
	}
	limit := distillReplyLimit
	for attempt := 0; ; attempt++ {
		body, err := json.Marshal(map[string]any{
			"model": model, "max_tokens": limit, "system": system,
			"messages": []map[string]any{{"role": "user", "content": user}},
		})
		if err != nil {
			return "", err
		}
		body = gateway.WithSideEffort(body, model, effort)
		req, err := http.NewRequestWithContext(ctx, "POST", gateway.URL()+"/v1/messages", strings.NewReader(string(body)))
		if err != nil {
			return "", err
		}
		req.RemoteAddr = "127.0.0.1:0"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("x-api-key", gateway.TokenFor(agent))
		rec := httptest.NewRecorder()
		gw.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			// the gateway fails a reply cut at its length with no text
			// (cutVoidFailed) rather than passing it on as max_tokens
			if next := retryAfterUnknownLength(voidCut(rec), "", unknownLevels, attempt); next > 0 {
				limit = next
				continue
			}
			msg := strings.TrimSpace(rec.Body.String())
			var e struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(rec.Body.Bytes(), &e) == nil && e.Error.Message != "" {
				msg = e.Error.Message
			}
			if len(msg) > 300 {
				msg = msg[:300] + "…"
			}
			return "", fmt.Errorf("%d: %s", rec.Code, msg)
		}
		var out struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StopReason string `json:"stop_reason"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			return "", fmt.Errorf("a reply that isn't a message: %w", err)
		}
		var b strings.Builder
		for _, c := range out.Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		text := b.String()
		next := retryAfterUnknownLength(out.StopReason, text, unknownLevels, attempt)
		if next == 0 {
			return text, nil
		}
		limit = next
	}
}

// voidCut is the stop reason of a failed reply that the gateway says was
// cut at its length having said nothing, "" for any other failure.
func voidCut(rec *httptest.ResponseRecorder) string {
	if gateway.CutVoid(rec.Body.Bytes()) {
		return "max_tokens"
	}
	return ""
}

// keepDistilling reads conversations into memory while ctx lasts, a few
// minutes after start and then every hour, through the gateway gw gives,
// and only while it gives one (memdistill.Keep's serves); retention and
// the nightly tidy go with it.
func keepDistilling(ctx context.Context, gw func() *gateway.Server) {
	memdistill.Keep(ctx, MemoryFirst, time.Hour, distillAuto, completeThrough(gw), func() bool { return gw() != nil })
}

// MemoryFirst is how long after a backend starts memory is first kept; a
// variable for tests.
var MemoryFirst = 5 * time.Minute

// memoryKept is closed once the memory workers the backend started
// (startBackend) have returned; a variable for tests.
var memoryKept <-chan struct{}

// keepMemory keeps memory while ctx lasts, as every backend does, the
// app's, magpie web's and magpie serve's alike: conversations read, the
// nightly tidy and retention (keepDistilling), and the memories read for
// search by meaning (keepEmbedding). Before, only the app started them,
// so a headless magpie web or magpie serve never read a conversation,
// tidied, pruned or read a memory for search by meaning on its own
// (#7399, #6113). gw gives the gateway this process serves, nil while
// another magpie has it. The channel is closed once both have returned,
// after ctx ends.
func keepMemory(ctx context.Context, gw func() *gateway.Server) <-chan struct{} {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		// what an import left To review before imports were kept goes
		// in use at start, not an hour on (ApocalypseYun on X)
		if n, err := memory.KeepImportsContext(ctx); ctx.Err() != nil {
			return
		} else if err != nil {
			log.Println("memory: keeping imports:", err)
		} else if n > 0 {
			log.Printf("memory: %d imported memories in use", n)
		}
		keepDistilling(ctx, gw)
	}()
	go func() {
		defer wg.Done()
		keepEmbedding(ctx)
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	return done
}

// KeepMemory is keepMemory for `magpie serve`, which serves gw itself
// without the app's backend.
func KeepMemory(ctx context.Context, gw *gateway.Server) <-chan struct{} {
	return keepMemory(ctx, func() *gateway.Server { return gw })
}

func memoryDistillRoutes(mux *http.ServeMux, service sdk.MemoryDistillationService) {
	mux.HandleFunc("GET /api/memory/distill", func(rw http.ResponseWriter, r *http.Request) {
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	// {on, model, effort?, days?, keep?}: switched or a model picked;
	// switched on, it reads at once. effort and days, when sent, pick the
	// reasoning level and how far back it reads; a longer range reads at
	// once too. keep sets whether the next read puts findings in use at once.
	mux.HandleFunc("POST /api/memory/distill", func(rw http.ResponseWriter, r *http.Request) {
		var in sdk.MemoryDistillationSettings
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if in.Model != "" && !strings.Contains(in.Model, "/") {
			fail(rw, fmt.Errorf("a model's id such as codex/gpt-5.5, not %q", in.Model))
			return
		}
		read, err := service.Configure(in)
		if err != nil {
			fail(rw, err)
			return
		}
		if read && served.Load() != nil {
			service.ReadNow(backendCtx)
		}
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	mux.HandleFunc("POST /api/memory/distill/run", func(rw http.ResponseWriter, r *http.Request) {
		if served.Load() == nil {
			adminError(rw, http.StatusConflict, "the gateway isn't served by this magpie")
			return
		}
		service.ReadNow(backendCtx)
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	mux.HandleFunc("POST /api/memory/distill/stop", func(rw http.ResponseWriter, r *http.Request) {
		service.Stop()
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	// {on}: the nightly tidy switched; the first is due at the next night
	mux.HandleFunc("POST /api/memory/dream", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			On bool `json:"on"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if err := service.SetDream(in.On); err != nil {
			fail(rw, err)
			return
		}
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	mux.HandleFunc("POST /api/memory/dream/run", func(rw http.ResponseWriter, r *http.Request) {
		if served.Load() == nil {
			adminError(rw, http.StatusConflict, "the gateway isn't served by this magpie")
			return
		}
		service.DreamNow(backendCtx)
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	mux.HandleFunc("POST /api/memory/dream/undo", func(rw http.ResponseWriter, r *http.Request) {
		if err := service.Undo(); err != nil {
			fail(rw, err)
			return
		}
		v, err := readDistill(service)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
}
