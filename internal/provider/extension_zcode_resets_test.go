package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func (host *fixtureExtensionProviderHost) CallModuleRead(ctx context.Context, scope sdk.Scope, revision, config, epoch string,
	request sdk.ModuleCallRequest,
) (json.RawMessage, error) {
	if revision != "fixture" || config != "0" || epoch != "" {
		return nil, errors.New("wrong fixture read selection")
	}
	return host.Call(ctx, scope.Plugin, sdk.MethodModuleCall, scope, request, nil)
}

func TestZCodeResetInventoryOnSDKQuotaCard(t *testing.T) {
	for _, tc := range []struct {
		name    string
		windows string
		pool    bool
	}{
		{"no week", `[{"name":"5 hours","used":51}]`, true},
		{"finite week", `[{"name":"5 hours","used":51},{"name":"Weekly","used":0}]`, false},
		{"uncapped week", `[{"name":"5 hours","used":51},{"name":"Weekly","used":0,"aside":true,"unknown":true,"asOf":1700000000000,"error":"Uncapped informational window is not an authoritative routing allowance"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkZCodeResetInventoryOnSDKQuotaCard(t, tc.windows, tc.pool)
		})
	}
}

func checkZCodeResetInventoryOnSDKQuotaCard(t *testing.T, windows string, pool bool) {
	t.Helper()
	host := fixtureExtensionProvider(t, true)
	host.manifest.Contract.Version.Minor = 4
	host.manifest.ID, host.manifest.Providers[0].ID = "zcode", "zcode"
	host.manifest.Contract.Capabilities = append(host.manifest.Contract.Capabilities, sdk.ModuleRPC)
	host.manifest.Actions = []sdk.ActionDescriptor{{ID: "reset.status", Effect: "read", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	account, err := host.store.SaveAccount(extensionhost.Account{Plugin: "zcode", Provider: "zcode", ID: "paid",
		Auth: json.RawMessage(`{"fixture":true}`)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	logins, found := extensionLogins(ExtensionProviderID("zcode", "zcode"))
	if !found || len(logins) != 1 {
		t.Fatalf("fixture SDK account missing: %d, found=%v", len(logins), found)
	}
	now := time.Now().Truncate(time.Millisecond)
	soon, late := now.Add(time.Hour), now.Add(24*time.Hour)
	inventory := json.RawMessage(fmt.Sprintf(`{"available_five_hour_resets":[{"expire_at":%d},{"expire_at":%d}],"available_week_resets":[{"expire_at":%d}]}`,
		late.UnixMilli(), now.Add(-time.Hour).UnixMilli(), soon.UnixMilli()))
	var resetCalls int
	var readErr error
	host.call = func(_ context.Context, method string, scope sdk.Scope, input any, _ func(extensionhost.Event) error) (json.RawMessage, error) {
		if scope.Account != account.ID || scope.Generation != account.Generation {
			return nil, fmt.Errorf("wrong scope: %+v", scope)
		}
		switch method {
		case sdk.MethodProviderUsage:
			return json.RawMessage(fmt.Sprintf(`{"revision":%q,"windows":%s}`, input.(sdk.UsageRequest).Revision, windows)), nil
		case sdk.MethodModuleCall:
			req, ok := input.(sdk.ModuleCallRequest)
			if !ok || req.Action != "reset.status" || scope.Operation != "" {
				return nil, fmt.Errorf("not a reset inventory read: %#v %+v", input, scope)
			}
			resetCalls++
			return inventory, readErr
		}
		return nil, fmt.Errorf("unexpected call %s", method)
	}
	readings, _, _ := loginUsageAt(t.Context(), logins[0].Agent)
	if got := readings[logins[0].User]; len(got.Windows) == 0 || got.Error != "" || got.FiveHourResetPool || resetCalls != 0 {
		t.Fatalf("routing quota performed a display read: %+v, calls=%d", got, resetCalls)
	}
	fetch := perLogin(t.Context(), logins, cardFace{name: "ZCode"})[0]
	got := fetch()
	r := got.Resets
	if got.Error != "" || got.FiveHourResetPool != pool || r == nil || r.Source != "zcode" || r.Count != 2 || r.FiveHour != 1 || r.Weekly != 1 ||
		r.Until == nil || !r.Until.Equal(soon) || r.Each[0].Window != "weekly" || r.Each[1].Window != "fiveHour" {
		t.Fatalf("SDK quota card lost its typed reset inventory: %+v, error=%q", r, got.Error)
	}
	inventory = json.RawMessage(`{"available_five_hour_resets":[],"available_week_resets":[]}`)
	if got := fetch(); got.Resets == nil || got.Resets.Count != 0 || got.FiveHourResetPool != pool {
		t.Fatalf("confirmed zero was lost: %+v", got.Resets)
	}
	readErr = errors.New("fixture reset status unavailable")
	if got := fetch(); got.Error != "" || got.Resets != nil || got.FiveHourResetPool || len(got.Windows) == 0 {
		t.Fatalf("failed reset read disturbed quota or invented zero: %+v", got)
	}
}

func TestZCodeFiveHourResetPoolRequiresKnownQuota(t *testing.T) {
	five := QuotaWindow{Name: "5 hours"}
	for _, q := range []SubscriptionQuota{
		{Windows: []QuotaWindow{{Name: "MCP", Aside: true}}},
		{Windows: []QuotaWindow{{Name: "5 hours", Aside: true}}},
		{Windows: []QuotaWindow{{Name: "5 hours", Unlimited: true}}},
		{Windows: []QuotaWindow{{Name: "5 hours", Unknown: true}}},
		{Windows: []QuotaWindow{five, {Name: "Weekly", Unknown: true, Aside: true, Error: "ZCode did not report a valid used value"}}},
		{Windows: []QuotaWindow{five}, Error: "ZCode quota contains an informational window"},
		{Windows: []QuotaWindow{five}, ReadDeferred: true},
		{Windows: []QuotaWindow{five}, AsOf: new(time.Now())},
	} {
		if zcodeFiveHourResetPool(q) {
			t.Fatalf("pooled ambiguous or stale quota: %+v", q)
		}
	}
	if !zcodeFiveHourResetPool(SubscriptionQuota{Windows: []QuotaWindow{five, {Name: "Weekly", Unlimited: true}}}) {
		t.Fatal("explicitly unlimited week did not pool")
	}
}
