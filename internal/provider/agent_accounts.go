package provider

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/yetone/magpie/internal/settings"
)

// An agent can be set to use one account or key of a provider (nb5p on
// Discord: Claude Code on one key of a relay, Codex on another, so the
// relay's dashboard shows each one's use). Provider.AgentAccounts keeps
// it, the agent's id (usage.AgentOf's) to the account's or key's id
// (AccountIDs); the gateway holds the agent's requests to it
// (access.Identity.HeldToAgent). An agent not in it uses the provider as
// every caller does.

// SetAgentAccount sets the account or key of provider id that agent
// uses, ref an account's or key's id or the name it is shown by; "" to
// let the agent use every one again.
func SetAgentAccount(id, agent, ref string) error {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" {
		return fmt.Errorf("which agent?")
	}
	p, err := Find(id)
	if err != nil {
		return err
	}
	ref = strings.TrimSpace(ref)
	if ref != "" {
		a, ok := p.agentAccountRef(ref)
		if !ok {
			return fmt.Errorf("%s has no account or key %q", p.Name, ref)
		}
		ref = a
	}
	if p.AgentAccounts[agent] == ref {
		return nil
	}
	m := maps.Clone(p.AgentAccounts)
	if ref == "" {
		delete(m, agent)
	} else {
		if m == nil {
			m = map[string]string{}
		}
		m[agent] = ref
	}
	p.AgentAccounts = m
	return Save(*p)
}

// agentAccountRef is ref, an account's or key's id or name, as p's
// AccountIDs give its id.
func (p Provider) agentAccountRef(ref string) (string, bool) {
	return matchAccountRef(p, p.AccountIDs(), ref)
}

func matchAccountRef(p Provider, ids []AccountRef, ref string) (string, bool) {
	for _, a := range ids {
		if strings.EqualFold(a.ID, ref) {
			return a.ID, true
		}
	}
	for _, a := range ids {
		if strings.EqualFold(a.User, ref) || strings.EqualFold(a.Shown(p), ref) {
			return a.ID, true
		}
	}
	return "", false
}

// resolveAgentAccount maps a saved agent pin ref to a verified current id
// via AccountIDsContext, and retains ref when current identities cannot
// be read or do not match so callers fail closed on p while still
// permitting fallbacks to other providers.
func (p Provider) resolveAgentAccount(ctx context.Context, ref string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return ref
	}
	if p.Account != nil && !p.IsExtension() {
		off, err := settings.AccountDiscoveryOffNow()
		if err != nil {
			return ref
		}
		if off {
			if !p.publicAccount() && !(p.IsPlugin() && publicPlugin(*p.Account.plugin)) {
				return ref
			}
		} else if _, err := readCurrentLogins(); err != nil {
			return ref
		}
	}
	if a, ok := matchAccountRef(p, p.AccountIDsContext(ctx), ref); ok {
		return a
	}
	return ref
}

// AgentAccountContext is the resolved account or key id agent is set to
// use on p, the raw saved ref when it cannot be resolved, or "" when
// agent has no pin on p.
func (p Provider) AgentAccountContext(ctx context.Context, agent string) string {
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" {
		return ""
	}
	ref := savedAgentAccount(p.AgentAccounts, agent)
	if ref == "" {
		return ""
	}
	return p.resolveAgentAccount(ctx, ref)
}

// AgentAccounts is every account or key agent is set to use, one a
// provider, as an account list keeps them ("<provider>/<id>"). A saved
// reference that cannot be resolved still holds its provider fail-closed;
// explicit RemoveKey clears a removed key's pin.
func AgentAccounts(agent string) []string {
	return AgentAccountsContext(context.Background(), agent)
}

// AgentAccountsContext is AgentAccounts using ctx for current account
// identity reads, retaining any saved reference that cannot be resolved.
func AgentAccountsContext(ctx context.Context, agent string) []string {
	if ctx == nil {
		ctx = context.Background()
	}
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" || !agentAccountSaved(agent) {
		return nil
	}
	if ctx.Err() != nil {
		return savedAgentAccountEntries(agent, nil)
	}
	inventory := sharedProviderInventoryContext(ctx)
	var out []string
	seen := map[string]bool{}
	for _, p := range inventory.providers {
		ref := p.AgentAccounts[agent]
		if ref == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		out = append(out, p.ID+"/"+p.resolveAgentAccount(ctx, ref))
	}
	out = append(out, savedAgentAccountEntries(agent, seen)...)
	return out
}

func savedAgentAccount(m map[string]string, agent string) string {
	for k, v := range m {
		if v = strings.TrimSpace(v); v != "" && strings.EqualFold(strings.TrimSpace(k), agent) {
			return v
		}
	}
	return ""
}

func savedAgentAccountEntries(agent string, seen map[string]bool) []string {
	var out []string
	for _, sp := range storedFile().Providers {
		if sp.ID == "" || seen[sp.ID] {
			continue
		}
		if ref := savedAgentAccount(sp.AgentAccounts, agent); ref != "" {
			if seen == nil {
				seen = map[string]bool{}
			}
			seen[sp.ID] = true
			out = append(out, sp.ID+"/"+ref)
		}
	}
	return out
}

// agentAccountSaved is whether any saved provider sets agent to an
// account, read from the parsed file: the gateway asks for every request
// of an agent, a Codex model list and a socket outside a request's hold
// among them, where building every provider (each sign-in read) would be
// a second build for one list (TestCodexModelListBuildsProvidersOnce).
func agentAccountSaved(agent string) bool {
	for _, p := range storedFile().Providers {
		if savedAgentAccount(p.AgentAccounts, agent) != "" {
			return true
		}
	}
	return false
}

// normalAgentAccounts is m as it is kept: agents in lower case, none
// with no account.
func normalAgentAccounts(m map[string]string) map[string]string {
	var out map[string]string
	for k, v := range m {
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[k] = v
	}
	return out
}
