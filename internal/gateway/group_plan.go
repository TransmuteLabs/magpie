package gateway

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/pluginrt"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/routes"
)

// GroupPlan is where a group's requests would go now, as its editor shows
// it under the routing picked (humorce on Discord): the gateway's own
// plan of the group (planGroup) over the state it has now, made dry — no
// request sent, nothing recorded, no pool's turn, round, probe or
// Until used up moved (routes.PlanPreview).
type GroupPlan struct {
	Routing     string `json:"routing"`
	Approximate bool   `json:"approximate,omitempty"` // the serving gateway's state is unavailable
	// Depends says what decides the order besides what is shown: "fit",
	// the request's length (Small context first takes the smallest window
	// that holds it); "manual", the member the user picked takes every
	// request; "plugin", the plugin whose routing it is orders each
	// request, and isn't asked for a preview — the rows are in their
	// listed order.
	Depends string `json:"depends,omitempty"`
	// PluginOrder also reports a plugin dependency when Depends names fit
	// or a manual pick.
	PluginOrder bool `json:"pluginOrder,omitempty"`
	// Rows is the Chat plan before request-specific admission. Out lists
	// members the planner leaves out, such as paused or capped seats.
	Rows []PlanRow `json:"rows"`
	Out  []PlanRow `json:"out,omitempty"`
}

// PlanRow is one key or account of a GroupPlan, with what the gateway
// weighed it by (Weighed) and the group's member it is of, as the group
// spells it.
type PlanRow struct {
	Weighed
	Member string `json:"member"`
	// Share is, in a group routed by weight, the part of its requests
	// the member takes while those awake share them (Group.Weights).
	Share float64 `json:"share,omitempty"`
	// Paused: a pause rule holds the member now.
	Paused bool `json:"paused,omitempty"`
}

// planFrom is the API a preview plans a request for: keys made for one
// API are weighed for it as System One's are.
const planFrom = provider.Chat

type groupPlanPreview struct {
	routing *routes.PlanPreview
	allows  func(provider.Provider) bool
	hidden  map[string]bool
}

type groupPlanPreviewContext struct{}

// PlanGroup is g's GroupPlan, for a draft not saved yet as well: its
// members found now (provider.PreviewMembersOf), the pauses that hold for a
// request with no agent or folder named, the manual group's rules
// waiting as the gateway's do (Group.Live).
func (s *Server) PlanGroup(ctx context.Context, g provider.Group) GroupPlan {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, groupPlanPreviewContext{}, true)
	approximate := s == nil
	if approximate {
		s = &Server{strategyCatalog: routingWithExtensions(pluginrt.ProcessRuntime().RoutingCatalog(), extension.Default())}
	}
	g = g.Live()
	preview := &groupPlanPreview{routing: s.routingCatalog().NewPlanPreview()}
	if len(g.Accounts) > 0 {
		who := access.Caller(ctx).HeldToGroup(cmp.Or(g.Name, g.ID), g.Accounts)
		current := provider.CurrentAccountIDs(ctx)
		preview.hidden = make(map[string]bool)
		preview.allows = func(p provider.Provider) bool { return accountAllowed(ctx, who, p, current) }
	}
	out := GroupPlan{Routing: g.Routing, Approximate: approximate, Rows: []PlanRow{}}
	strategy, served := preview.routing.Find(g.Routing)
	switch {
	case g.Routing == provider.Manual:
		out.Depends = "manual"
	case strategy.Order == nil:
		out.Routing = provider.Ordered
		if served {
			out.Depends = "plugin"
		}
	case g.Routing == provider.SmallFirst:
		out.Depends = "fit"
	}
	ms := provider.PreviewMembersOf(g)
	live, _ := provider.PausedOut(g, ms, "", "", time.Now())
	// the member a row is of: the one reached through the row's own
	// groups first, as two groups in the group may each have the model
	// on accounts of their own (abcd___1 on Discord), else the first
	memberOf := func(w Weighed) string {
		first := ""
		for _, m := range ms {
			if m.Provider.ID == w.Provider && m.Model == w.Model && len(m.Path) > 0 {
				if slices.Equal(m.Groups(), w.Via) {
					return m.Path[0]
				}
				if first == "" {
					first = m.Path[0]
				}
			}
		}
		return first
	}
	showShares := out.Routing == provider.Weighted
	if len(live) > 0 {
		cs, pl := s.planGroupAs(ctx, g, live, planFrom, nil, preview)
		for i, c := range cs {
			if i >= len(pl.order) {
				break
			}
			if preview.hidden[c.rest] {
				// The live round still gives this member a turn before
				// admission filters it, so the visible weights cannot
				// predict how often the remaining members will serve.
				showShares = false
				continue
			}
			out.Rows = append(out.Rows, PlanRow{Weighed: pl.order[i], Member: cmp.Or(c.member, memberOf(pl.order[i]))})
		}
		for _, w := range pl.left {
			if w.Held || preview.hidden[w.ID] {
				continue
			}
			out.Out = append(out.Out, PlanRow{Weighed: w, Member: memberOf(w)})
		}
	}
	if preview.routing.UsesPlugin() {
		if out.Depends == "" {
			out.Depends = "plugin"
		}
		out.PluginOrder = out.Depends != "plugin"
	}
	for _, m := range ms {
		if len(m.Path) == 0 || slices.ContainsFunc(live, func(l provider.Member) bool {
			return l.Provider.ID == m.Provider.ID && l.Model == m.Model && slices.Equal(l.Path, m.Path)
		}) {
			continue
		}
		out.Out = append(out.Out, PlanRow{Weighed: Weighed{Provider: m.Provider.ID, Name: m.Provider.Name, Icon: m.Provider.Icon, Model: m.Model, Kind: "provider"}, Member: m.Path[0], Paused: true})
	}
	if showShares {
		shareOut(g, out.Rows)
	}
	return out
}

// shareOut sets each row's Share: its member's weight over those of the
// members with a row awake, as the group's round shares requests among
// those not resting.
func shareOut(g provider.Group, rows []PlanRow) {
	seen, total := map[string]bool{}, 0
	for _, r := range rows {
		if r.Rest == nil && !seen[r.Member] {
			seen[r.Member] = true
			total += g.MemberWeight(r.Member)
		}
	}
	if total == 0 {
		return
	}
	for i := range rows {
		if seen[rows[i].Member] {
			rows[i].Share = float64(g.MemberWeight(rows[i].Member)) / float64(total)
		}
	}
}
