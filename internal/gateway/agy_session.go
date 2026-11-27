package gateway

import (
	"net/http"
	"slices"
	"time"
)

const agySessionRefusal = "This session is bound to a different Antigravity account. Restore that account or start a new session."

func agyAccount(candidate candidate) string {
	if candidate.p.Account == nil || candidate.p.Account.User == "" {
		return ""
	}
	if candidate.p.Account.Agent == "antigravity" {
		return candidate.who()
	}
	switch candidate.p.PluginProvider() {
	case "antigravity", "agy-cli":
		return candidate.who()
	}
	return ""
}

func agySessionKey(header http.Header) string {
	if session := sessionOf(header); session != "" {
		return "\x00agy-account|" + session
	}
	return ""
}

func agySessionOwner(key, claim string) string {
	if key == "" {
		return ""
	}
	now := time.Now()
	sticks.Lock()
	stored, found := stickOf(key)
	if !found || now.Sub(stored.at) > stickKeep {
		stored = stick{}
	}
	write := claim != "" && (stored.who == "" || claim == stored.who && now.Sub(stored.at) > time.Hour)
	if write {
		stored = stick{who: claim, at: now}
		sticks.m[key] = stored
	}
	sticks.Unlock()
	if write {
		noteSticks()
	}
	return stored.who
}

func permitsAgyAccount(owner string, entry candidate) bool {
	account := agyAccount(entry)
	return account == "" || account == owner
}

func keepAgySession(header http.Header, candidates []candidate, plan planned) ([]candidate, planned, bool) {
	usesAgy := func(entry candidate) bool { return agyAccount(entry) != "" }
	if !slices.ContainsFunc(candidates, usesAgy) && !slices.ContainsFunc(plan.held, usesAgy) && !slices.ContainsFunc(plan.capped, usesAgy) {
		return candidates, plan, false
	}
	owner := agySessionOwner(agySessionKey(header), "")
	if owner == "" {
		return candidates, plan, false
	}
	blocked := func(entry candidate) bool { return !permitsAgyAccount(owner, entry) }
	if !slices.ContainsFunc(candidates, blocked) && !slices.ContainsFunc(plan.held, blocked) && !slices.ContainsFunc(plan.capped, blocked) {
		return candidates, plan, false
	}
	candidates, plan, ready := keepCandidates(candidates, plan, func(entry candidate) bool { return !blocked(entry) })
	return candidates, plan, !ready
}
