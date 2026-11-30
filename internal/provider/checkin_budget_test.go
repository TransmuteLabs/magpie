package provider

import (
	"context"
	"errors"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/settings"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TestCheckinRoundKeepsBuiltinTwoMinuteDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		runner := checkinRunnerFunc{
			clockFunc: func() time.Time { return now },
			checkinFunc: func(ctx context.Context, _ bool) []WorkBuddyCheckin {
				time.Sleep(3 * time.Minute)
				if err := ctx.Err(); err != nil {
					return []WorkBuddyCheckin{{Outcome: CheckinFailed, Msg: err.Error()}}
				}
				return []WorkBuddyCheckin{{Outcome: CheckinDone}}
			},
		}
		var loop wbCheckinLoop
		got := loop.tick(context.Background(), runner)
		if len(got) != 1 || got[0].Outcome != CheckinFailed || got[0].Msg != context.DeadlineExceeded.Error() {
			t.Fatalf("built-in check-in after a 3m operation: %+v", got)
		}
	})
}

func TestPluginCheckinOwnBudgetLetsBothAccountsFinishPastRound(t *testing.T) {
	pluginCheckinBudgetFixture(t, "budget-a", "budget-b")
	old := pluginAccountCheckin
	var calls []string
	pluginAccountCheckin = func(ctx context.Context, id, account string) (plugin.Checkin, error) {
		calls = append(calls, account)
		if id != "fakeco" || ctx.Value(checkinBudgetTestKey{}) != "round-value" {
			t.Fatalf("plugin call context/provider: id=%q value=%v", id, ctx.Value(checkinBudgetTestKey{}))
		}
		time.Sleep(3 * time.Minute)
		if err := ctx.Err(); err != nil {
			return plugin.Checkin{}, err
		}
		return plugin.Checkin{Outcome: CheckinClaimed}, nil
	}
	t.Cleanup(func() { pluginAccountCheckin = old })
	synctest.Test(t, func(t *testing.T) {
		parent := context.WithValue(context.Background(), checkinBudgetTestKey{}, "round-value")
		var loop wbCheckinLoop
		c := pluginCheckiner{now: func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }}
		rs := loop.tick(parent, c)
		if len(rs) != 2 || rs[0].Outcome != CheckinClaimed || rs[1].Outcome != CheckinClaimed {
			t.Fatalf("plugin accounts after round budget: %+v", rs)
		}
	})
	if len(calls) != 2 {
		t.Fatalf("plugin account calls = %d, want 2", len(calls))
	}
}

func TestPluginCheckinParentCancellationAfterRoundStopsNextAccount(t *testing.T) {
	pluginCheckinBudgetFixture(t, "cancel-a", "cancel-b", "cancel-c")
	old := pluginAccountCheckin
	var calls int
	pluginAccountCheckin = func(ctx context.Context, _, _ string) (plugin.Checkin, error) {
		calls++
		if calls == 1 {
			time.Sleep(3 * time.Minute)
			return plugin.Checkin{Outcome: CheckinClaimed}, nil
		}
		select {
		case <-ctx.Done():
			return plugin.Checkin{}, ctx.Err()
		case <-time.After(3 * time.Minute):
			return plugin.Checkin{Outcome: CheckinClaimed}, nil
		}
	}
	t.Cleanup(func() { pluginAccountCheckin = old })
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(4*time.Minute, cancel)
		var loop wbCheckinLoop
		c := pluginCheckiner{now: func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }}
		rs := loop.tick(parent, c)
		if len(rs) != 1 || rs[0].Outcome != CheckinClaimed || calls != 2 {
			t.Fatalf("parent cancellation after round: %+v, calls=%d", rs, calls)
		}
	})
}

// A check-in that runs its own budget out is a slow plugin, not one that
// got no answer: it waits wbCheckinRetry, never the offline 1, 2, 4
// minutes, each of which started the plugin's day over (#7894).
func TestPluginCheckinBudgetSpentIsNotOffline(t *testing.T) {
	pluginCheckinBudgetFixture(t, "slow-a")
	old := pluginAccountCheckin
	pluginAccountCheckin = func(ctx context.Context, _, _ string) (plugin.Checkin, error) {
		<-ctx.Done()
		return plugin.Checkin{}, ctx.Err()
	}
	t.Cleanup(func() { pluginAccountCheckin = old })
	synctest.Test(t, func(t *testing.T) {
		var loop wbCheckinLoop
		c := pluginCheckiner{now: func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }}
		rs := loop.tick(context.Background(), c)
		if len(rs) != 1 || rs[0].Outcome != CheckinFailed {
			t.Fatalf("a check-in past its budget: %+v", rs)
		}
		if rs[0].Offline || rs[0].retryAfter() != wbCheckinRetry {
			t.Fatalf("a check-in past its budget was taken for offline: offline=%v, again in %s", rs[0].Offline, rs[0].retryAfter())
		}
	})
	// a caller's own cancellation is not the budget's
	synctest.Test(t, func(t *testing.T) {
		round, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ctx, stop := withCheckinBudget(round)
		defer stop()
		<-ctx.Done()
		if r := checkinBudgetFailed(round, ctx, ctx.Err()); !r.Offline {
			t.Fatalf("the caller's deadline read as the budget's: %+v", r)
		}
	})
}

func TestExtensionCheckinBudgetPreservesOnlyCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		round, stop := context.WithCancel(t.Context())
		defer stop()
		account, cancel := context.WithTimeout(round, time.Second)
		defer cancel()
		<-account.Done()
		if got := extensionCheckinPreflightFailure(round, account, account.Err()); got.Outcome != CheckinFailed || got.Offline {
			t.Fatalf("slow native check-in used the offline retry: %+v", got)
		}
		stop()
		if got := extensionCheckinPreflightFailure(round, round, round.Err()); got.Outcome != "" {
			t.Fatalf("caller cancellation replaced saved check-in history: %+v", got)
		}
	})
}

func TestExtensionCheckinPreflightHandlesWireTruncatedCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(500 * time.Microsecond)
		round, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		account, cancel := context.WithTimeout(round, time.Minute)
		defer cancel()
		rpcDeadline := &sdk.Error{Code: "deadline", Message: "extension call deadline exceeded"}

		time.Sleep(time.Second)
		if got := extensionCheckinPreflightFailure(round, account, rpcDeadline); got.Outcome != CheckinFailed {
			t.Fatalf("premature worker deadline hid failure: %+v", got)
		}
		if round.Err() != nil {
			t.Fatalf("premature worker deadline waited for round expiry: %v", round.Err())
		}

		time.Sleep(time.Second - 500*time.Microsecond)
		if round.Err() != nil {
			t.Fatalf("caller deadline already expired before wire boundary: %v", round.Err())
		}
		if got := extensionCheckinPreflightFailure(round, account, rpcDeadline); got.Outcome != "" {
			t.Fatalf("wire-truncated caller deadline replaced saved check-in history: %+v", got)
		}
		if !errors.Is(round.Err(), context.DeadlineExceeded) {
			t.Fatalf("wire-truncated caller deadline returned before round expired: %v", round.Err())
		}

		longer, stopLonger := context.WithTimeout(t.Context(), time.Minute)
		defer stopLonger()
		shorter, cancelShorter := context.WithTimeout(longer, time.Second)
		defer cancelShorter()
		<-shorter.Done()
		if got := extensionCheckinPreflightFailure(longer, shorter, rpcDeadline); got.Outcome != CheckinFailed || got.Offline {
			t.Fatalf("account budget deadline under longer caller deadline misclassified: %+v", got)
		}
	})
}

func pluginCheckinBudgetFixture(t *testing.T, keys ...string) []pluginCheckinProvider {
	t.Helper()
	pluginCheckinSandbox(t, keys...)
	s := settings.Load()
	s.PluginCheckins = map[string]bool{"fakeco": true}
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pluginCheckinPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	ps := pluginCheckinProviders(context.Background())
	if len(ps) != 1 || len(ps[0].accounts) != len(keys) {
		t.Fatalf("plugin check-in fixture: %+v", ps)
	}
	return ps
}

func TestCheckinBudgetKeepsParentValuesAndOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := context.WithValue(context.Background(), checkinBudgetTestKey{}, "round-value")
		ctx, cancel := withCheckinBudget(parent)
		defer cancel()
		if got := ctx.Value(checkinBudgetTestKey{}); got != "round-value" {
			t.Fatalf("budget context value = %v, want round-value", got)
		}
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(time.Now().Add(checkinBudget)) {
			t.Fatalf("budget deadline = %v, %v; want ten minutes", deadline, ok)
		}
		synctest.Wait()
		time.Sleep(checkinBudget)
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("budget error = %v, want deadline exceeded", ctx.Err())
		}
	})
}

func TestCheckinBudgetHonorsParentCancellationAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		ctx, stop := withCheckinBudget(parent)
		cancel()
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatalf("canceled parent error = %v, want canceled", ctx.Err())
		}
		stop()

		parent, cancel = context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ctx, stop = withCheckinBudget(parent)
		defer stop()
		time.Sleep(time.Minute)
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("parent deadline error = %v, want deadline exceeded", ctx.Err())
		}
	})
}

type checkinBudgetTestKey struct{}

type checkinRunnerFunc struct {
	clockFunc   func() time.Time
	checkinFunc func(context.Context, bool) []WorkBuddyCheckin
}

func (f checkinRunnerFunc) clock() time.Time {
	return f.clockFunc()
}

func (f checkinRunnerFunc) checkinNow(ctx context.Context, soon bool) []WorkBuddyCheckin {
	return f.checkinFunc(ctx, soon)
}
