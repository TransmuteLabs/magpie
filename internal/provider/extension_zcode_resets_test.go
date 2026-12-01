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
	host := fixtureExtensionProvider(t, true)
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
			return json.RawMessage(`{"usage":{},"windows":[{"name":"5 hours","used":51}]}`), nil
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
	if got := readings[logins[0].User]; len(got.Windows) != 1 || got.Error != "" || resetCalls != 0 {
		t.Fatalf("routing quota performed a display read: %+v, calls=%d", got, resetCalls)
	}
	fetch := perLogin(t.Context(), logins, cardFace{name: "ZCode"})[0]
	got := fetch()
	r := got.Resets
	if got.Error != "" || r == nil || r.Source != "zcode" || r.Count != 2 || r.FiveHour != 1 || r.Weekly != 1 ||
		r.Until == nil || !r.Until.Equal(soon) || r.Each[0].Window != "weekly" || r.Each[1].Window != "fiveHour" {
		t.Fatalf("SDK quota card lost its typed reset inventory: %+v, error=%q", r, got.Error)
	}
	inventory = json.RawMessage(`{"available_five_hour_resets":[],"available_week_resets":[]}`)
	if got := fetch(); got.Resets == nil || got.Resets.Count != 0 {
		t.Fatalf("confirmed zero was lost: %+v", got.Resets)
	}
	readErr = errors.New("fixture reset status unavailable")
	if got := fetch(); got.Error != "" || got.Resets != nil || len(got.Windows) != 1 {
		t.Fatalf("failed reset read disturbed quota or invented zero: %+v", got)
	}
}
