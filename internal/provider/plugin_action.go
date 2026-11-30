package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/yetone/magpie/internal/plugin"
)

// A plugin's usage card can name buttons of its own (auth.usage's
// actions: the vendor's banked resets used, its top-up page opened),
// which the plugin runs on the user's click (auth.action). magpie runs
// none by itself and has no vendor's action in it: it hands the click to
// the plugin, says what came of it, opens the https page the plugin
// gives, and reads the card again.

// A card's label is supplied by the plugin and can coincide with another
// user's label. Bind the action to the exact login and sign-in generation.
func pluginCardActionRef(provider, user, id string, selected *pluginUsageSelection) string {
	body, _ := json.Marshal([8]string{
		provider, accountKey(user), id, selected.Agent, selected.Slot,
		selected.LoginID, selected.Epoch, selected.AuthEpoch,
	})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// errNoCardAction is a card with no such action, or no plugin behind it.
var errNoCardAction = errors.New("this card has no such action")

// RunPluginAction runs the action id of provider's card for account user
// (the card's provider and user, as the Usage page has them), as the
// plugin does it, and reads the card again. It is the user's click:
// nothing in magpie calls it on its own.
func RunPluginAction(ctx context.Context, provider, user, id, ref string) (plugin.ActionResult, error) {
	pp, selected, ok := pluginCardAccount(ctx, provider, user, id, ref)
	if !ok {
		return plugin.ActionResult{}, errNoCardAction
	}
	actx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	r, err := plugin.AccountAction(ViaLogin(actx, provider, selected.User), pp.ID, selected.Slot, id, &selected.AuthEpoch)
	cancel()
	if err != nil {
		return r, err
	}
	// Read the card again so it shows what the action did.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	RefreshUsage(rctx, provider, selected.User)
	cancel()
	return r, err
}

// pluginCardAccount resolves only the account that advertised the action.
func pluginCardAccount(ctx context.Context, provider, user, id, ref string) (plugin.Provider, *pluginUsageSelection, bool) {
	if len(ref) != sha256.Size*2 || ctx.Err() != nil {
		return plugin.Provider{}, nil, false
	}
	if off, err := currentUsageDiscovery(ctx); off || err != nil {
		return plugin.Provider{}, nil, false
	}
	for _, pp := range plugin.Cached() {
		if PluginID(pp.ID) != provider || !pp.Actions || !pp.Usage || !pp.SignedIn ||
			UsageWithheld(pp.ID) || movingNow(pp.ID) || currentSubscriptionOwners(ctx).frozen(pp.ID) {
			continue
		}
		for _, p := range storedFile().Providers {
			if (p.ID == provider || p.ID == pp.ID && PluginServes(pp.ID)) && (p.Hidden || p.Off) {
				return plugin.Provider{}, nil, false
			}
		}
		for _, l := range pluginLoginsContext(ctx, pp) {
			selected := pluginUsageOf(pp, l)
			if ref == pluginCardActionRef(provider, user, id, selected) {
				return pp, selected, true
			}
		}
	}
	return plugin.Provider{}, nil, false
}
