package gateway

import (
	"context"
	"net/http"
	"strings"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
)

// pinScope is what a request pinned to one account (AccountHeader) may be
// told of magpie's accounts when the one it names can't serve it: the
// same as AccountsPath tells it (accountsList). A 404 that listed every
// account and the name the user gave each went to any caller, a gateway
// key held to some accounts and kept from the quotas included, which
// learned every email and label behind the gateway by naming one that
// isn't there.
type pinScope struct {
	// name says the caller may be told the account by name
	name func(Weighed) bool
	// use says the caller may use it: one it may not is answered as no
	// such account, so naming accounts finds out none
	use func(Weighed) bool
}

// told says sc lets its caller be told w by name; a nil scope tells all.
func (sc *pinScope) told(w Weighed) bool { return sc == nil || sc.name == nil || sc.name(w) }

// uses says sc lets its caller use w; a nil scope uses all.
func (sc *pinScope) uses(w Weighed) bool { return sc == nil || sc.use == nil || sc.use(w) }

// pinnedCappedMessage applies the pin's disclosure rules when the aggregate
// refusal is returned before pinTo can handle the request.
func pinnedCappedMessage(r *http.Request, msg string) string {
	if strings.TrimSpace(r.Header.Get(AccountHeader)) == "" ||
		(local(r) || sharedWith(r)) && !heldKey(access.Caller(r.Context())) {
		return msg
	}
	return "usage limit reached: no account for this model is available within magpie's limits"
}

// pinScopeOf is r's pinScope, read as accountsList reads it: this
// machine, or another the gateway is shared with on the local network,
// is told every account; a gateway key held to a budget, models or
// accounts only those it may use, and none when its owner keeps it from
// the quotas (scopeQuotas). Another machine the gateway isn't shared
// with is told none.
func pinScopeOf(r *http.Request) *pinScope {
	none := func(Weighed) bool { return false }
	ctx := r.Context()
	who := access.Caller(ctx).BeforeAgent()
	shared := local(r) || sharedWith(r)
	if !heldKey(who) {
		if !shared {
			return &pinScope{name: none}
		}
		return nil
	}
	refs := make(map[string][]provider.AccountRef)
	use := func(w Weighed) bool { return pinAllows(ctx, who, w, refs) }
	if !who.Quotas || !shared {
		return &pinScope{name: none, use: use}
	}
	scope := newQuotaScope(who, provider.ListedProviderEntries(ctx))
	return &pinScope{name: func(w Weighed) bool { return scope.weighed(w) && use(w) }, use: use}
}

// weighed says the key may be told w's account or key by name, as the
// accounts list tells it (quotaScope.account): of a provider it may use
// some models of alone, only one that serves one of them.
func (s *quotaScope) weighed(w Weighed) bool {
	if !s.provider(w.Provider) {
		return false
	}
	if s.every[w.Provider] {
		return true
	}
	p, err := provider.Find(w.Provider)
	if err != nil || w.Who == "" {
		return false
	}
	for _, a := range p.AccountIDs() {
		if strings.EqualFold(a.ID, w.Who) || strings.EqualFold(a.User, w.Who) {
			return s.account(w.Provider, a)
		}
	}
	return false
}

// pinAllows says who may use w's account or key, as accountAllowed says
// it of a candidate. A key row already carries its fingerprint. An account
// row carries the login user, which must resolve to one current stable id.
func pinAllows(ctx context.Context, who access.Identity, w Weighed, refs map[string][]provider.AccountRef) bool {
	if ctx.Err() != nil || w.Held {
		return false
	}
	if len(who.Accounts) == 0 {
		return true
	}
	if w.Kind == "key" {
		id, ok := strings.CutPrefix(w.ID, w.Provider+"#")
		return ok && id != "" && who.AllowsAccount(w.Provider, id)
	}
	if w.Kind != "account" || w.Who == "" {
		return false
	}
	accounts, found := refs[w.Provider]
	if !found {
		if p, err := provider.FindContext(ctx, w.Provider); err == nil {
			accounts = p.AccountIDsContext(ctx)
		}
		refs[w.Provider] = accounts
	}
	var id string
	for _, a := range accounts {
		if a.Key || !strings.EqualFold(a.User, w.Who) {
			continue
		}
		if a.ID == "" || (id != "" && !strings.EqualFold(id, a.ID)) {
			return false
		}
		id = a.ID
	}
	return ctx.Err() == nil && id != "" && who.AllowsAccount(w.Provider, id)
}
