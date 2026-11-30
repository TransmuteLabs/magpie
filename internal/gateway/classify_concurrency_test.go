package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	sdk "github.com/yetone/magpie/pkg/extension"
)

type classifyResult struct {
	v      verdict
	cached bool
	err    error
}

func resetClassified(t *testing.T) {
	t.Helper()
	reset := func() {
		classified.Lock()
		defer classified.Unlock()
		clear(classified.m)
		clear(classified.failed)
		clear(classified.last)
		clear(classified.group)
		clear(classified.inflight)
	}
	reset()
	t.Cleanup(reset)
}

func TestConcurrentClassificationSharesAnswer(t *testing.T) {
	resetClassified(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		results := make(chan classifyResult, 17)
		var calls atomic.Int32
		want := verdict{Intent: "refactoring", Effort: "high", Score: 2, Sure: 0.9}
		ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			calls.Add(1)
			<-release
			return want, nil
		}
		run := func() {
			v, cached, err := classify(ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
			results <- classifyResult{v, cached, err}
		}
		go run()
		synctest.Wait()
		for range 16 {
			go run()
		}
		synctest.Wait()
		if n := calls.Load(); n != 1 {
			t.Errorf("concurrent calls = %d, want 1", n)
		}
		close(release)
		synctest.Wait()
		shared := 0
		for range 17 {
			got := <-results
			if got.v != want || got.err != nil {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
			if got.cached {
				shared++
			}
		}
		if shared != 16 {
			t.Fatalf("shared answers = %d, want 16", shared)
		}
		v, cached, err := classify(ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
		if v != want || !cached || err != nil || calls.Load() != 1 {
			t.Fatalf("completed cache = %+v, %v, %v; calls = %d", v, cached, err, calls.Load())
		}
	})
}

func TestConcurrentClassificationSharesPartialAnswerAndAsksAgain(t *testing.T) {
	resetClassified(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		results := make(chan classifyResult, 2)
		var calls atomic.Int32
		partial := verdict{Intent: "refactoring", Said: "1"}
		complete := verdict{Intent: "refactoring", Said: "1", Effort: "high", Score: 2}
		effortErr := errors.New("the effort answer was invalid")
		ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			if calls.Add(1) == 1 {
				<-release
				return partial, effortFailed{effortErr}
			}
			return complete, nil
		}
		run := func() {
			value, cached, err := classifyContext(t.Context(), ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
			results <- classifyResult{value, cached, err}
		}
		go run()
		synctest.Wait()
		go run()
		synctest.Wait()
		close(release)
		for range 2 {
			got := <-results
			if got.v != partial || got.cached || !errors.Is(got.err, effortErr) {
				t.Errorf("partial answer = %+v, cached = %v, error = %v", got.v, got.cached, got.err)
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("partial answer dispatched %d questions, want 1", calls.Load())
		}
		run()
		if got := <-results; got.v != complete || got.cached || got.err != nil || calls.Load() != 2 {
			t.Fatalf("next answer = %+v, cached = %v, error = %v, calls = %d", got.v, got.cached, got.err, calls.Load())
		}
	})
}

func TestClassificationCanceledBeforePublishingPartialAnswer(t *testing.T) {
	resetClassified(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
		cancel()
		return verdict{Intent: "refactoring"}, effortFailed{errors.New("the effort answer was invalid")}
	}
	value, cached, err := classifyContext(ctx, ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
	if value != (verdict{}) || cached || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled classifier published %+v, cached = %v, error = %v", value, cached, err)
	}
}

func TestConcurrentClassificationDistinctKeys(t *testing.T) {
	resetClassified(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		results := make(chan classifyResult, 7)
		var calls atomic.Int32
		want := verdict{Intent: "refactoring"}
		ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			calls.Add(1)
			<-release
			return want, nil
		}
		for _, input := range []struct {
			model   string
			intents []string
			prev    before
			effort  bool
			text    string
		}{
			{t.Name(), []string{"refactoring"}, before{}, false, "rename"},
			{t.Name() + "/other", []string{"refactoring"}, before{}, false, "rename"},
			{t.Name(), []string{"testing"}, before{}, false, "rename"},
			{t.Name(), []string{"refactoring"}, before{Intent: "refactoring"}, false, "rename"},
			{t.Name(), []string{"refactoring"}, before{Effort: "high"}, false, "rename"},
			{t.Name(), []string{"refactoring"}, before{}, true, "rename"},
			{t.Name(), []string{"refactoring"}, before{}, false, "test"},
		} {
			go func() {
				v, cached, err := classify(ask, access.Identity{}, input.model, input.intents, input.prev, input.effort, input.text)
				results <- classifyResult{v, cached, err}
			}()
		}
		synctest.Wait()
		if n := calls.Load(); n != 7 {
			t.Errorf("distinct calls = %d, want 7", n)
		}
		close(release)
		synctest.Wait()
		for range 7 {
			if got := <-results; got.v != want || got.cached || got.err != nil {
				t.Fatalf("distinct result = %+v", got)
			}
		}
	})
}

func TestConcurrentClassificationSharesFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		rests bool
	}{
		{"upstream", errors.New("classifier down"), true},
		{"answer", answerError{errors.New("not a number")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetClassified(t)
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				results := make(chan classifyResult, 2)
				var calls atomic.Int32
				want := verdict{Intent: "refactoring"}
				ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
					n := calls.Add(1)
					<-release
					if n == 1 {
						return want, tc.err
					}
					return want, nil
				}
				run := func() {
					v, cached, err := classify(ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, false, "rename")
					results <- classifyResult{v, cached, err}
				}
				go run()
				synctest.Wait()
				go run()
				synctest.Wait()
				if n := calls.Load(); n != 1 {
					t.Errorf("concurrent calls = %d, want 1", n)
				}
				close(release)
				synctest.Wait()
				for range 2 {
					if got := <-results; got.v != (verdict{}) || got.cached || !errors.Is(got.err, tc.err) {
						t.Fatalf("shared failure = %+v, want %v", got, tc.err)
					}
				}
				if tc.rests {
					_, cached, err := classify(ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, false, "rename")
					if cached || err == nil || !strings.Contains(err.Error(), "not asked again") || calls.Load() != 1 {
						t.Fatalf("cooldown = %v, %v; calls = %d", cached, err, calls.Load())
					}
					time.Sleep(classifyRest + time.Second)
				}
				v, cached, err := classify(ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, false, "rename")
				if v != want || cached || err != nil || calls.Load() != 2 {
					t.Fatalf("retry = %+v, %v, %v; calls = %d", v, cached, err, calls.Load())
				}
			})
		})
	}
}

func TestClassifierTerminalRestPrecedesCacheAndNewWaiters(t *testing.T) {
	resetClassified(t)
	synctest.Test(t, func(t *testing.T) {
		affected := access.Identity{Accounts: []string{"judge/affected"}}
		other := access.Identity{Accounts: []string{"judge/other"}}
		release := make(chan struct{})
		var releaseOnce sync.Once
		allow := func() { releaseOnce.Do(func() { close(release) }) }
		defer allow()
		var calls atomic.Int32
		want := verdict{Intent: "bug", Said: "1", Effort: "medium"}
		ask := func(_ access.Identity, _ string, _ []string, _ before, _ bool, text string) (verdict, error) {
			calls.Add(1)
			switch text {
			case "terminal":
				return verdict{}, &decisionOperationError{
					cause:  &sdk.Error{Code: "fixture_failed", Message: "accepted operation failed", Outcome: "accepted"},
					module: "fixture", operation: "receipt",
				}
			case "in flight":
				<-release
			}
			return want, nil
		}
		run := func(scope access.Identity, text string) classifyResult {
			value, cached, err := classifyContext(t.Context(), ask, scope, t.Name(), []string{"bug"}, before{}, true, text)
			return classifyResult{value, cached, err}
		}
		checkRest := func(result classifyResult) {
			t.Helper()
			var failure *decisionOperationError
			if result.v != (verdict{}) || result.cached || !terminalExtensionError(result.err) ||
				!errors.As(result.err, &failure) || failure.operation != "" {
				t.Errorf("terminal rest leaked a result or a receipt: %+v", result)
			}
		}
		if got := run(other, "warm"); got.v != want || got.cached || got.err != nil {
			t.Fatalf("warm-up = %+v", got)
		}
		owner, waiter, newcomer := make(chan classifyResult, 1), make(chan classifyResult, 1), make(chan classifyResult, 1)
		go func() { owner <- run(affected, "in flight") }()
		synctest.Wait()
		go func() { waiter <- run(affected, "in flight") }()
		synctest.Wait()
		if got := run(affected, "terminal"); !terminalExtensionError(got.err) {
			t.Fatalf("terminal fixture = %+v", got)
		}
		checkRest(run(affected, "warm"))
		go func() { newcomer <- run(affected, "in flight") }()
		synctest.Wait()
		select {
		case got := <-newcomer:
			checkRest(got)
		default:
			t.Error("a new caller joined a flight during terminal rest")
		}
		if got := run(other, "warm"); got.v != want || !got.cached || got.err != nil {
			t.Errorf("unaffected scope lost the memo: %+v", got)
		}
		allow()
		for index, result := range []classifyResult{<-owner, <-waiter} {
			if result.v != want || result.cached != (index == 1) || result.err != nil {
				t.Errorf("admitted caller %d lost its result: %+v", index, result)
			}
		}
		time.Sleep(classifyRest - time.Nanosecond)
		checkRest(run(affected, "in flight"))
		time.Sleep(time.Nanosecond)
		if got := run(affected, "in flight"); got.v != want || !got.cached || got.err != nil || calls.Load() != 3 {
			t.Errorf("expired terminal rest lost the complete memo: %+v, asks=%d", got, calls.Load())
		}
	})
}

func TestClassifierIntentFailedPreservesTerminalRest(t *testing.T) {
	newReq := func(text string) *Request {
		return &Request{
			Effort: "medium",
			Messages: []Message{{
				Role:  "user",
				Parts: []Part{{Kind: Text, Text: text}},
			}},
		}
	}
	t.Run("late_intent_failed_keeps_terminal_rest", func(t *testing.T) {
		fresh(t)
		resetClassified(t)
		synctest.Test(t, func(t *testing.T) {
			affected := access.Identity{Accounts: []string{"judge/affected"}}
			other := access.Identity{Accounts: []string{"judge/other"}}
			release := make(chan struct{})
			var releaseOnce sync.Once
			allow := func() { releaseOnce.Do(func() { close(release) }) }
			defer allow()
			var calls atomic.Int32
			want := verdict{Intent: "bug", Said: "1", Effort: "medium", Score: 1}
			partial := verdict{Effort: "high", Score: 2}
			intentErr := errors.New("decisions declined intent")
			ask := func(_ access.Identity, _ string, _ []string, _ before, _ bool, text string) (verdict, error) {
				calls.Add(1)
				switch text {
				case "terminal":
					return verdict{}, &decisionOperationError{
						cause:  &sdk.Error{Code: "fixture_failed", Message: "accepted operation failed", Outcome: "accepted"},
						module: "fixture", operation: "receipt",
					}
				case "in flight":
					<-release
					return partial, intentFailed{intentErr}
				}
				return want, nil
			}
			run := func(scope access.Identity, text string) classifyResult {
				value, cached, err := classifyContext(t.Context(), ask, scope, t.Name(), []string{"bug"}, before{}, true, text)
				return classifyResult{value, cached, err}
			}
			if got := run(other, "warm"); got.v != want || got.cached || got.err != nil {
				t.Fatalf("warm-up = %+v", got)
			}
			owner, waiter := make(chan classifyResult, 1), make(chan classifyResult, 1)
			go func() { owner <- run(affected, "in flight") }()
			synctest.Wait()
			go func() { waiter <- run(affected, "in flight") }()
			synctest.Wait()
			if got := run(affected, "terminal"); !terminalExtensionError(got.err) {
				t.Fatalf("terminal fixture = %+v", got)
			}
			allow()
			for index, result := range []classifyResult{<-owner, <-waiter} {
				if result.v != partial || result.cached || !errors.Is(result.err, intentErr) {
					t.Errorf("admitted caller %d lost partial intentFailed result: %+v", index, result)
				}
			}
			time.Sleep(classifyRest - time.Nanosecond)
			g := provider.Group{
				ID:         "intent-terminal",
				Name:       "Intent terminal",
				Members:    []string{"target/default", "target/chosen"},
				Accounts:   []string{"judge/affected"},
				Classifier: t.Name(),
				Effort:     provider.EffortAuto,
				Rules:      []provider.Rule{{Use: "target/chosen", Intent: "bug"}},
			}
			wrapped := func(held access.Identity, model string, intents []string, prev before, effort bool, text string) (verdict, error) {
				v, cached, err := classifyContext(t.Context(), ask, held, model, intents, prev, effort, text)
				v.cached = cached
				return v, err
			}
			hit := ruleFor("after-intent-failed", g, nil, newReq("after intent failed"), "", wrapped, "")
			var shared *decisionOperationError
			if hit == nil || hit.terminal == nil || !terminalExtensionError(hit.terminal) ||
				!errors.As(hit.terminal, &shared) || shared.operation != "" || shared.module != "" ||
				hit.Use != "" || hit.N != 0 || calls.Load() != 3 {
				t.Fatalf("intentFailed cleared terminal rest: hit=%+v calls=%d", hit, calls.Load())
			}
			if got := run(other, "warm"); got.v != want || !got.cached || got.err != nil {
				t.Errorf("unaffected scope lost the memo: %+v", got)
			}
			time.Sleep(time.Nanosecond)
			after := ruleFor("after-terminal-expiry", g, nil, newReq("after terminal expiry"), "", wrapped, "")
			if after == nil || after.terminal != nil || after.Use != "target/chosen" || after.N != 1 || calls.Load() != 4 {
				t.Fatalf("expired terminal rest did not resume routing: hit=%+v calls=%d", after, calls.Load())
			}
		})
	})
	t.Run("terminal_wrapped_intent_failed", func(t *testing.T) {
		fresh(t)
		resetClassified(t)
		var calls atomic.Int32
		partial := verdict{Effort: "high", Score: 2}
		terminalErr := &decisionOperationError{
			cause:  &sdk.Error{Code: "fixture_failed", Message: "accepted operation failed", Outcome: "accepted"},
			module: "fixture", operation: "receipt",
		}
		ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			calls.Add(1)
			return partial, intentFailed{terminalErr}
		}
		g := provider.Group{
			ID:         "intent-terminal-wrapped",
			Name:       "Intent terminal wrapped",
			Members:    []string{"target/default", "target/chosen"},
			Accounts:   []string{"judge/affected"},
			Classifier: t.Name(),
			Effort:     provider.EffortAuto,
			Rules:      []provider.Rule{{Use: "target/chosen", Intent: "bug"}},
		}
		wrapped := func(held access.Identity, model string, intents []string, prev before, effort bool, text string) (verdict, error) {
			v, cached, err := classifyContext(t.Context(), ask, held, model, intents, prev, effort, text)
			v.cached = cached
			return v, err
		}
		first := ruleFor("wrapped-first", g, nil, newReq("wrapped first"), "", wrapped, "")
		var owner *decisionOperationError
		if first == nil || first.terminal == nil || !terminalExtensionError(first.terminal) ||
			!errors.As(first.terminal, &owner) || owner.module != "fixture" || owner.operation != "receipt" ||
			first.Pick != "" || first.Use != "" {
			t.Fatalf("terminal intentFailed published partial verdict or lost receipt: hit=%+v", first)
		}
		second := ruleFor("wrapped-second", g, nil, newReq("wrapped second"), "", wrapped, "")
		var shared *decisionOperationError
		if second == nil || second.terminal == nil || !terminalExtensionError(second.terminal) ||
			!errors.As(second.terminal, &shared) || shared.module != "" || shared.operation != "" ||
			calls.Load() != 1 {
			t.Fatalf("terminal intentFailed failed to fence next turn: hit=%+v calls=%d", second, calls.Load())
		}
	})
	t.Run("ordinary_rest_clears_on_intent_failed", func(t *testing.T) {
		fresh(t)
		resetClassified(t)
		synctest.Test(t, func(t *testing.T) {
			affected := access.Identity{Accounts: []string{"judge/affected"}}
			release := make(chan struct{})
			var releaseOnce sync.Once
			allow := func() { releaseOnce.Do(func() { close(release) }) }
			defer allow()
			var calls atomic.Int32
			want := verdict{Intent: "bug", Said: "1", Effort: "medium", Score: 1}
			partial := verdict{Effort: "high", Score: 2}
			intentErr := errors.New("decisions declined intent")
			ask := func(_ access.Identity, _ string, _ []string, _ before, _ bool, text string) (verdict, error) {
				calls.Add(1)
				switch text {
				case "ordinary":
					return verdict{}, errors.New("classifier down")
				case "in flight":
					<-release
					return partial, intentFailed{intentErr}
				}
				return want, nil
			}
			run := func(text string) classifyResult {
				value, cached, err := classifyContext(t.Context(), ask, affected, t.Name(), []string{"bug"}, before{}, true, text)
				return classifyResult{value, cached, err}
			}
			owner := make(chan classifyResult, 1)
			go func() { owner <- run("in flight") }()
			synctest.Wait()
			if got := run("ordinary"); got.err == nil {
				t.Fatalf("ordinary failure fixture = %+v", got)
			}
			allow()
			if got := <-owner; got.v != partial || !errors.Is(got.err, intentErr) {
				t.Fatalf("in flight intentFailed = %+v", got)
			}
			if got := run("after ordinary"); got.v != want || got.cached || got.err != nil || calls.Load() != 3 {
				t.Fatalf("ordinary rest did not clear after intentFailed: %+v calls=%d", got, calls.Load())
			}
		})
	})
}

func TestClassifierOwnerCancelLetsActiveWaiterClassify(t *testing.T) {
	t.Run("active_waiters_retry_and_route", func(t *testing.T) {
		fresh(t)
		resetClassified(t)
		synctest.Test(t, func(t *testing.T) {
			g := provider.Group{
				ID:         "cancel-waiter",
				Name:       "Cancel waiter",
				Members:    []string{"target/default", "target/chosen"},
				Accounts:   []string{"judge/a"},
				Classifier: t.Name(),
				Rules:      []provider.Rule{{Use: "target/chosen", Intent: "bug"}},
			}
			req := &Request{Messages: []Message{{Role: "user", Parts: []Part{{Kind: Text, Text: "fix this shared bug"}}}}}
			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			defer cancelOwner()
			retryRelease := make(chan struct{})
			var retryOnce sync.Once
			allowRetry := func() { retryOnce.Do(func() { close(retryRelease) }) }
			defer allowRetry()
			var calls atomic.Int32
			want := verdict{Intent: "bug", Said: "1"}
			askFor := func(ctx context.Context) classifier {
				raw := func(_ access.Identity, model string, _ []string, _ before, _ bool, _ string) (verdict, error) {
					if calls.Add(1) == 1 {
						<-ctx.Done()
						return verdict{}, fmt.Errorf("%s gave no answer in %s", model, 8*time.Second)
					}
					select {
					case <-retryRelease:
						return want, nil
					case <-ctx.Done():
						return verdict{}, ctx.Err()
					}
				}
				return func(held access.Identity, model string, intents []string, prev before, effort bool, text string) (verdict, error) {
					v, cached, err := classifyContext(ctx, raw, held, model, intents, prev, effort, text)
					v.cached = cached
					return v, err
				}
			}
			ownerHit, waiter1Hit, waiter2Hit := make(chan *RuleHit, 1), make(chan *RuleHit, 1), make(chan *RuleHit, 1)
			go func() { ownerHit <- ruleFor("owner", g, nil, req, "", askFor(ownerCtx), "") }()
			synctest.Wait()
			go func() { waiter1Hit <- ruleFor("waiter-1", g, nil, req, "", askFor(t.Context()), "") }()
			go func() { waiter2Hit <- ruleFor("waiter-2", g, nil, req, "", askFor(t.Context()), "") }()
			synctest.Wait()
			if n := calls.Load(); n != 1 {
				t.Fatalf("initial concurrent calls = %d, want 1", n)
			}
			cancelOwner()
			synctest.Wait()
			<-ownerHit
			allowRetry()
			synctest.Wait()
			w1, w2 := <-waiter1Hit, <-waiter2Hit
			if n := calls.Load(); n != 2 {
				t.Fatalf("calls after owner cancel = %d, want 2", n)
			}
			cachedCount := 0
			for index, hit := range []*RuleHit{w1, w2} {
				if hit == nil || hit.terminal != nil || hit.N != 1 || hit.Use != "target/chosen" ||
					hit.Classified == nil || hit.Classified.Intent != "bug" || hit.Classified.Error != "" {
					t.Errorf("active waiter %d lost classification after owner cancel: hit=%+v", index, hit)
				}
				if hit != nil && hit.Classified != nil && hit.Classified.Cached {
					cachedCount++
				}
			}
			if cachedCount != 1 {
				t.Errorf("coalesced retry cached count = %d, want 1", cachedCount)
			}
			if why, _, ok := ClassifierFailure(g.Classifier); ok {
				t.Errorf("owner cancel left model failure recorded: %q", why)
			}
			if why, _, ok := GroupClassifierFailure(g.ID, g.Classifier); ok {
				t.Errorf("owner cancel left group failure recorded: %q", why)
			}
		})
	})
	t.Run("owner_cancel_partial_answers", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			partial verdict
			err     error
		}{
			{"effort_failed", verdict{Intent: "refactoring"}, effortFailed{errors.New("the effort answer was invalid")}},
			{"intent_failed", verdict{Effort: "high", Score: 2}, intentFailed{errors.New("decisions declined intent")}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetClassified(t)
				synctest.Test(t, func(t *testing.T) {
					ownerCtx, cancelOwner := context.WithCancel(t.Context())
					defer cancelOwner()
					release := make(chan struct{})
					var calls atomic.Int32
					want := verdict{Intent: "refactoring", Effort: "high", Score: 2}
					ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
						if calls.Add(1) == 1 {
							<-release
							return tc.partial, tc.err
						}
						return want, nil
					}
					ownerRes, waiterRes := make(chan classifyResult, 1), make(chan classifyResult, 1)
					go func() {
						v, cached, err := classifyContext(ownerCtx, ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
						ownerRes <- classifyResult{v, cached, err}
					}()
					synctest.Wait()
					go func() {
						v, cached, err := classifyContext(t.Context(), ask, access.Identity{}, t.Name(), []string{"refactoring"}, before{}, true, "rename this package")
						waiterRes <- classifyResult{v, cached, err}
					}()
					synctest.Wait()
					cancelOwner()
					close(release)
					synctest.Wait()
					if got := <-ownerRes; got.v != (verdict{}) || got.cached || !errors.Is(got.err, context.Canceled) {
						t.Errorf("canceled owner published partial answer: %+v", got)
					}
					if got := <-waiterRes; got.v != want || got.cached || got.err != nil || calls.Load() != 2 {
						t.Errorf("active waiter did not recover from owner cancel: %+v calls=%d", got, calls.Load())
					}
				})
			})
		}
	})
	t.Run("owner_cancel_terminal_does_not_replay", func(t *testing.T) {
		resetClassified(t)
		synctest.Test(t, func(t *testing.T) {
			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			defer cancelOwner()
			release := make(chan struct{})
			var calls atomic.Int32
			terminalErr := &decisionOperationError{
				cause:  &sdk.Error{Code: "fixture_failed", Message: "accepted operation failed", Outcome: "accepted"},
				module: "fixture", operation: "receipt",
			}
			ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
				calls.Add(1)
				<-release
				return verdict{}, terminalErr
			}
			ownerRes, waiterRes := make(chan classifyResult, 1), make(chan classifyResult, 1)
			go func() {
				v, cached, err := classifyContext(ownerCtx, ask, access.Identity{}, t.Name(), []string{"bug"}, before{}, false, "terminal shared")
				ownerRes <- classifyResult{v, cached, err}
			}()
			synctest.Wait()
			go func() {
				v, cached, err := classifyContext(t.Context(), ask, access.Identity{}, t.Name(), []string{"bug"}, before{}, false, "terminal shared")
				waiterRes <- classifyResult{v, cached, err}
			}()
			synctest.Wait()
			cancelOwner()
			close(release)
			synctest.Wait()
			gotOwner := <-ownerRes
			var ownerOp *decisionOperationError
			if gotOwner.err != terminalErr || !errors.As(gotOwner.err, &ownerOp) || ownerOp.module != "fixture" || ownerOp.operation != "receipt" {
				t.Errorf("canceled owner lost terminal receipt: %+v", gotOwner)
			}
			gotWaiter := <-waiterRes
			var sharedOp *decisionOperationError
			if gotWaiter.v != (verdict{}) || gotWaiter.cached || !terminalExtensionError(gotWaiter.err) ||
				!errors.As(gotWaiter.err, &sharedOp) || sharedOp.module != "" || sharedOp.operation != "" ||
				calls.Load() != 1 {
				t.Errorf("active waiter replayed or leaked receipt on terminal cancel: %+v calls=%d", gotWaiter, calls.Load())
			}
		})
	})
}

func TestConcurrentClassificationPanicReleasesWaiters(t *testing.T) {
	resetClassified(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		panicked := make(chan any, 1)
		result := make(chan classifyResult, 1)
		var calls atomic.Int32
		ask := func(access.Identity, string, []string, before, bool, string) (verdict, error) {
			calls.Add(1)
			<-release
			panic("classifier panic")
		}
		go func() {
			defer func() { panicked <- recover() }()
			classify(ask, access.Identity{}, t.Name(), nil, before{}, false, "rename")
		}()
		synctest.Wait()
		go func() {
			v, cached, err := classify(ask, access.Identity{}, t.Name(), nil, before{}, false, "rename")
			result <- classifyResult{v, cached, err}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if got := <-panicked; got != "classifier panic" {
			t.Fatalf("panic = %v", got)
		}
		if got := <-result; got.cached || got.err == nil || calls.Load() != 1 {
			t.Fatalf("panic waiter = %+v; calls = %d", got, calls.Load())
		}
		want := verdict{Intent: "refactoring"}
		retry := func(access.Identity, string, []string, before, bool, string) (verdict, error) { return want, nil }
		v, cached, err := classify(retry, access.Identity{}, t.Name(), nil, before{}, false, "rename")
		if v != want || cached || err != nil {
			t.Fatalf("retry after panic = %+v, %v, %v", v, cached, err)
		}
	})
}
