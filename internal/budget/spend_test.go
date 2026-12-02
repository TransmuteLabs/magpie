package budget

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
)

func spendHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	Forget()
	t.Cleanup(Forget)
	catalog.Reset()
	t.Cleanup(catalog.Reset)
}

// Every key's Spending (CorrectRoad on X: each key's spend in dollars,
// as sub2api shows it) is what it used today, this month and in all,
// with no limit set: its own calls and those of a key issued under it,
// in tokens as a limit counts them and in cost at the Usage page's
// prices, a call with no known price counted apart. Another key's calls,
// a call turned away and one an app reported itself are in none of it.
// The limits AllOf gives come out the same beside it, and a call made
// after a read is in the next.
func TestAllWithSpendSumsEveryKeysWindows(t *testing.T) {
	spendHome(t)
	// $2 a million input, $10 a million output, cache writes free
	in, out, zero := 2.0, 10.0, 0.0
	if err := settings.Save(settings.Settings{ModelPrices: map[string]settings.ModelPrice{
		"p/m": {Input: &in, Output: &out, CacheRead: &zero, CacheWrite: &zero},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Open", "Held"} {
		if _, err := access.Update("add-key", access.Change{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	ks, _ := access.List()
	open, held := ks[0], ks[1]
	if _, err := access.Update("limit-key", access.Change{Key: held.ID, Limit: &access.Limit{Period: "day", Tokens: 10_000}}); err != nil {
		t.Fatal(err)
	}
	ks, _ = access.List()
	held = ks[1]

	// the middle of a month, so a call earlier this month isn't today's
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.Local)
	day, _ := access.Window("day", now)
	month, _ := access.Window("month", now)
	today := day.Add(now.Sub(day) / 2)
	earlier := month.Add(day.Sub(month) / 2)
	long := month.AddDate(0, -2, 0)
	for _, r := range []usage.Record{
		{Time: today, Provider: "p", Model: "m", Input: 1000, Output: 100, CacheWrite: 50, CacheRead: 9000, CallerKeyID: open.ID},
		{Time: today, Provider: "p", Model: "m", Input: 500, CallerKeyID: "issued", CallerIssuerID: open.ID},
		{Time: today, Provider: "q", Model: "unpriced", Input: 100, CallerKeyID: open.ID},
		{Time: earlier, Provider: "p", Model: "m", Input: 2000, CallerKeyID: open.ID},
		{Time: long, Provider: "p", Model: "m", Input: 3000, CallerKeyID: open.ID},
		{Time: today, Provider: "p", Model: "m", Input: 700, CallerKeyID: held.ID},
		{Time: today, Model: "m", Input: 4000, Status: 401, CallerKeyID: open.ID},
		{Time: today, Provider: "p", Model: "m", Input: 8000, Source: usage.SourceReported, CallerKeyID: open.ID},
	} {
		if r.Status == 0 {
			r.Status = 200
		}
		Append(r)
	}
	check := func(when string, got, want Spend) {
		t.Helper()
		if got.Calls != want.Calls || got.Tokens != want.Tokens || got.Unpriced != want.Unpriced || math.Abs(got.Cost-want.Cost) > 1e-9 {
			t.Fatalf("%s = %+v, want %+v", when, got, want)
		}
	}
	all, spend := AllWithSpend(ks, now)
	if len(all) != 2 || len(spend) != 2 {
		t.Fatalf("%d limits and %d spends for 2 keys", len(all), len(spend))
	}
	// 1150 tokens, $0.003; 500, $0.001; 100 unpriced; 2000, $0.004; 3000, $0.006
	check("Open today", spend[0].Today, Spend{Calls: 3, Tokens: 1750, Cost: 0.004, Unpriced: 1})
	check("Open this month", spend[0].Month, Spend{Calls: 4, Tokens: 3750, Cost: 0.008, Unpriced: 1})
	check("Open in all", spend[0].Total, Spend{Calls: 5, Tokens: 6750, Cost: 0.014, Unpriced: 1})
	check("Held today", spend[1].Today, Spend{Calls: 1, Tokens: 700, Cost: 0.0014})
	check("Held in all", spend[1].Total, Spend{Calls: 1, Tokens: 700, Cost: 0.0014})
	if len(all[0]) != 0 {
		t.Fatalf("a key with no limit has limits: %+v", all[0])
	}
	// as the Gateway page reads them
	got, _ := json.Marshal(all)
	if want, _ := json.Marshal(AllOf(ks, now)); string(got) != string(want) {
		t.Fatalf("limits beside the spend = %s, alone %s", got, want)
	}

	// a call after the read is in the next, from what that one kept
	Append(usage.Record{Time: today, Provider: "p", Model: "m", Output: 1000, Status: 200, CallerKeyID: open.ID})
	_, spend = AllWithSpend(ks, now)
	check("Open today, again", spend[0].Today, Spend{Calls: 4, Tokens: 2750, Cost: 0.014, Unpriced: 1})
	check("Open in all, again", spend[0].Total, Spend{Calls: 6, Tokens: 7750, Cost: 0.024, Unpriced: 1})
}

func TestAllWithSpendRepricesSettledBlock(t *testing.T) {
	spendHome(t)
	path := catalog.CachePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writePrice := func(input int) {
		t.Helper()
		body := fmt.Sprintf(`{"openai":{"id":"openai","models":{"gpt-spend-test":{"id":"gpt-spend-test","cost":{"input":%d,"output":10}}}}}`, input)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writePrice(2)
	catalog.Reset()
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.Local)
	keys := []access.Key{{ID: "first"}}
	r := usage.Record{Time: now, Provider: "openai", Model: "gpt-spend-test", Status: 529, HandedOn: true, Input: 1_000_000, CallerKeyID: keys[0].ID}
	usage.Append(r)
	// Complete the ledger's 512-row block. Only the handed-on attempt
	// belongs to the key, and no rows change between the price reads.
	other := r
	other.CallerKeyID = "other"
	for range 511 {
		usage.Append(other)
	}
	check := func(wantCost float64) {
		t.Helper()
		if got, known := usage.NewCoster()(r); !known || got != wantCost {
			t.Fatalf("fresh Usage price = %v (known %t), want %v", got, known, wantCost)
		}
		_, got := AllWithSpend(keys, now)
		want := Spend{Calls: 0, Tokens: int64(r.Input), Cost: wantCost}
		if got[0] != (Spending{Today: want, Month: want, Total: want}) {
			t.Fatalf("settled spend = %+v, want %+v in each window", got[0], want)
		}
	}
	check(2)
	writePrice(9)
	AllWithSpend(keys, now) // Sync has replaced the file but hasn't reset the loaded catalog yet.
	catalog.Reset()
	check(9)
	in, zero := 4.0, 0.0
	if err := settings.Save(settings.Settings{ModelPrices: map[string]settings.ModelPrice{
		"openai/gpt-spend-test": {Input: &in, Output: &zero, CacheRead: &zero, CacheWrite: &zero},
	}}); err != nil {
		t.Fatal(err)
	}
	check(4)
}
