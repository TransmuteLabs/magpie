package provider

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	extensionhost "github.com/yetone/magpie/internal/extension"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// ZCode names its ordinary paid windows "5 hours" and "Weekly". A missing
// percentage also projects to Unknown, so only its uncapped diagnostic
// identifies a weekly informational row as having no limit.
func zcodeFiveHourResetPool(q SubscriptionQuota) bool {
	if q.Error != "" || q.ReadDeferred || q.AsOf != nil {
		return false
	}
	var five, week bool
	for _, w := range q.Windows {
		switch w.Name {
		case "5 hours":
			if five || w.Aside || w.Unknown || w.Error != "" || w.Text || w.Unlimited || w.AsOf != nil || w.Balance != nil {
				return false
			}
			five = true
		case "Weekly":
			uncapped := w.Aside && w.Unknown && w.Error == "Uncapped informational window is not an authoritative routing allowance"
			if week || !(uncapped || w.Unlimited && !w.Unknown && w.Error == "" && w.AsOf == nil) {
				return false
			}
			week = true
		}
	}
	return five
}

func extensionZCodeResetInventory(ctx context.Context, proof *extensionUsageProof) *ResetCredits {
	scope := proof.stamp.Scope
	if scope.Plugin != "zcode" || scope.Provider != "zcode" || !proof.fresh {
		return nil
	}
	host, ok := proof.host.(interface {
		CallModuleRead(context.Context, sdk.Scope, string, string, string, sdk.ModuleCallRequest) (json.RawMessage, error)
	})
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ctx, err := extensionNetworkContext(extensionhost.WithSubscriptionOwnerRevision(ctx, proof.ownerRevision), scope)
	if err != nil || !proof.currentContext(ctx) {
		return nil
	}
	revision, config, _ := strings.Cut(proof.modelKey, "\x00")
	raw, err := host.CallModuleRead(ctx, scope, revision, config, proof.enableGeneration,
		sdk.ModuleCallRequest{Action: "reset.status", Input: json.RawMessage(`{}`)})
	if err != nil || !proof.currentContext(ctx) {
		return nil
	}
	return decodeZCodeResetInventory(raw, time.Now())
}

func decodeZCodeResetInventory(raw json.RawMessage, now time.Time) *ResetCredits {
	type card struct {
		Expires int64 `json:"expire_at"`
	}
	var status struct {
		Five []card `json:"available_five_hour_resets"`
		Week []card `json:"available_week_resets"`
	}
	if json.Unmarshal(raw, &status) != nil || status.Five == nil || status.Week == nil ||
		len(status.Five) > 4096 || len(status.Week) > 4096 {
		return nil
	}
	inventory := &ResetCredits{Source: "zcode", ByWindow: true}
	for _, group := range []struct {
		window  string
		cards   []card
		counter *int
	}{
		{"fiveHour", status.Five, &inventory.FiveHour},
		{"weekly", status.Week, &inventory.Weekly},
	} {
		for _, entry := range group.cards {
			if entry.Expires <= 0 || entry.Expires > 253402300799999 {
				return nil
			}
			until := time.UnixMilli(entry.Expires).UTC()
			if until.After(now) {
				*group.counter++
				inventory.Each = append(inventory.Each, ResetCard{Until: &until, Window: group.window})
			}
		}
	}
	sortResetCards(inventory.Each)
	inventory.Count = len(inventory.Each)
	if inventory.Count > 0 {
		inventory.Until = inventory.Each[0].Until
	}
	return inventory
}
