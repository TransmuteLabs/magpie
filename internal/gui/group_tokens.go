package gui

import (
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/lazyre"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// groupTokenDays is how many days a group's card draws its tokens over:
// two weeks, so the last seven are said beside the seven before them.
const groupTokenDays = 14

// priceDays is the furthest back a price is read from: a month's
// window that began longer ago than that is read from then.
const priceDays = 35

// priceCalls is the fewest calls of a model that said what they cost in
// credits for its price to be told (groupRate): one call's figure may be
// rounded by its vendor, or be a short reply's floor.
const priceCalls = 3

// fitCalls is the fewest calls of a model a price is fitted to its
// tokens of each kind from (spent.fit), and fitR2 how closely the fit
// must follow what they cost (centred R²); else the price is the
// model's credits over its tokens, whatever the group's mix.
const (
	fitCalls = 8
	fitR2    = 0.95
)

// groupTokens is each routing group's tokens, day by day, over the last
// groupTokenDays days, oldest first: the input and output of the calls
// that asked for it (group/<id>, a found group's auto/<model>), cache
// traffic aside, as the Usage page and a window's whole (WindowHolds)
// count tokens. A group's card on the Routing page draws them as a small
// chart and says the last seven days' sum, beside what its plans are
// reckoned to have left. A try handed on to another, one never sent and a
// call of no tokens are left out, as the savings leave them.
type groupTokens struct {
	Days   []string           `json:"days"`   // YYYY-MM-DD, the computer's own days
	Groups map[string][]int64 `json:"groups"` // by group id, one a day; only groups with a token
	// Rates is what a token of each group costs in a provider's own
	// credits, by group id, then provider id (groupRate): the card
	// reckons the tokens a window counted in credits has left by it,
	// so two groups on the same accounts, one of a dear model and one of
	// a cheap one, are told apart (chen on Discord). Only providers whose
	// replies said what each call cost (usage.Record.Credits, WorkBuddy's
	// usage.credit) have one.
	Rates map[string]map[string]groupRate `json:"rates,omitempty"`
	// Costs is what a million of each group's tokens cost on a provider
	// at API prices, in US dollars, by group id, then provider id
	// (groupRate, from the calls' own models at usage.APICoster): a
	// window whose whole is told in money (WindowSpend, chen on Discord)
	// has its tokens for the group by it.
	Costs map[string]map[string]groupRate `json:"costs,omitempty"`
}

// groupRate is what a group's tokens cost on one provider, in its plan's
// own credits: each of the group's models on it at what its calls on
// that provider cost since its account's credit window began this cycle
// (creditStarts), else over the groupTokenDays days when that start
// isn't known or fewer than priceCalls calls since it said a price
// (credits over input and output tokens, any group's call or none),
// weighed by the group's own tokens on that model in the groupTokenDays
// days.
// A group that sent none to the provider's measured models yet weighs
// each of them alike. Models with no measured price are left out of it.
// A group with none of its models measured there is told at what every
// call on the provider cost together (Average), so long as priceCalls
// said: a provider that prices its calls in credits is never reckoned
// from what magpie routed (holds), which leaves use outside magpie out
// (chen in #help). With fewer calls than that, PerM is 0 and the card
// says too few calls said their cost.
type groupRate struct {
	PerM    float64  `json:"perM"`              // credits a million tokens, input and output; 0: too few calls
	Models  []string `json:"models"`            // the models it is of, the most used first
	ByUse   bool     `json:"byUse"`             // weighed by the group's tokens; false: each model alike
	Calls   int      `json:"calls"`             // the calls their prices were read from
	Average bool     `json:"average,omitempty"` // none of Models priced: every model's calls on the provider together
	// Fit: a model's price was fitted to its calls' input, output and
	// cache reads, and told at the group's own mix of them (chen in
	// #help: cache reads cost a few percent of an input token each, so
	// the more of them come with a group's input and output, the dearer
	// a token of those).
	Fit bool `json:"fit,omitempty"`
}

var groupTokensRead struct {
	sync.Mutex
	at  time.Time
	out *groupTokens
}

// groupTokenUse is groupTokens as of now, read again at most once a
// minute (savingsKept): the page asks each time it draws the groups.
func groupTokenUse(now time.Time) groupTokens {
	groupTokensRead.Lock()
	defer groupTokensRead.Unlock()
	if o := groupTokensRead.out; o != nil && now.Sub(groupTokensRead.at) >= 0 && now.Sub(groupTokensRead.at) < savingsKept {
		return *o
	}
	out := sumGroupTokens(now)
	groupTokensRead.at, groupTokensRead.out = now, &out
	return out
}

// tokenMix is the tokens of a call, or of a group's calls, by kind.
type tokenMix struct{ in, write, out, read int64 }

func mixOf(r usage.Record) tokenMix {
	return tokenMix{int64(r.Input), int64(r.CacheWrite), int64(r.Output), int64(r.CacheRead)}
}

// tokens is what a group's Tokens row counts: input and output.
func (m tokenMix) tokens() int64 { return m.in + m.out }

// columns is m in millions as a price is fitted to it: input with the
// cache writes, output, cache reads.
func (m tokenMix) columns() [3]float64 {
	return [3]float64{float64(m.in+m.write) / 1e6, float64(m.out) / 1e6, float64(m.read) / 1e6}
}

func (m *tokenMix) plus(o tokenMix) {
	m.in += o.in
	m.write += o.write
	m.out += o.out
	m.read += o.read
}

// spent is what a model's calls said they cost (credits over tokens),
// or what they cost at API prices (credits in US dollars), and the sums
// a least-squares fit of the credits to each kind of token takes (fit).
type spent struct {
	credits float64
	tokens  int64
	calls   int
	xx      [3][3]float64
	xy      [3]float64
	yy      float64
}

// add counts one call of m's tokens that cost credits.
func (s *spent) add(credits float64, m tokenMix) {
	s.credits += credits
	s.tokens += m.tokens()
	s.calls++
	x := m.columns()
	for i := range x {
		s.xy[i] += x[i] * credits
		for j := range x {
			s.xx[i][j] += x[i] * x[j]
		}
	}
	s.yy += credits * credits
}

// fit is what a million of each kind of token costs (input with cache
// writes, output, cache reads), by least squares through the origin
// over s's calls, as chen fitted WorkBuddy's (MiniMax M4: 172.85,
// 691.39 and 10.37 credits). False, to take the ratio instead, with
// fewer than fitCalls calls, fewer than two kinds of token, kinds that
// always come in one proportion (no telling them apart), a price below
// nothing, or a fit that follows the credits less closely than fitR2.
func (s *spent) fit() ([3]float64, bool) {
	var a [3]float64
	if s == nil || s.calls < fitCalls || !(s.credits > 0) {
		return a, false
	}
	var on []int
	for i := range s.xx {
		if s.xx[i][i] > 0 {
			on = append(on, i)
		}
	}
	k := len(on)
	if k < 2 {
		return a, false
	}
	// solved scaled to unit diagonals, so a pivot's size says how far
	// its kind is told apart from the others
	scale := make([]float64, k)
	m := make([][]float64, k)
	for r, i := range on {
		scale[r] = math.Sqrt(s.xx[i][i])
	}
	for r, i := range on {
		m[r] = make([]float64, k+1)
		for c, j := range on {
			m[r][c] = s.xx[i][j] / (scale[r] * scale[c])
		}
		m[r][k] = s.xy[i] / scale[r]
	}
	for c := range k {
		p := c
		for r := c + 1; r < k; r++ {
			if math.Abs(m[r][c]) > math.Abs(m[p][c]) {
				p = r
			}
		}
		if math.Abs(m[p][c]) < 1e-6 {
			return a, false
		}
		m[c], m[p] = m[p], m[c]
		for r := range k {
			if r == c {
				continue
			}
			f := m[r][c] / m[c][c]
			for j := c; j <= k; j++ {
				m[r][j] -= f * m[c][j]
			}
		}
	}
	top := 0.0
	for r, i := range on {
		a[i] = m[r][k] / m[r][r] / scale[r]
		top = max(top, a[i])
	}
	sse := s.yy
	for i := range a {
		sse -= 2 * a[i] * s.xy[i]
		for j := range a {
			sse += a[i] * a[j] * s.xx[i][j]
		}
	}
	sst := s.yy - s.credits*s.credits/float64(s.calls)
	if !(sst > 0) || 1-max(0, sse)/sst < fitR2 {
		return a, false
	}
	for i := range a {
		if a[i] < -1e-9*top {
			return a, false
		}
		a[i] = max(0, a[i]) // a kind not charged for, to rounding
	}
	return a, true
}

// perM is what a million of the input and output of mix m costs: by
// s's fit when it has one and m is of tokens, else its credits over its
// tokens. Fitted says which.
func (s *spent) perM(m tokenMix) (perM float64, fitted bool) {
	if a, ok := s.fit(); ok && m.tokens() > 0 {
		x, c := m.columns(), 0.0
		for i := range x {
			c += a[i] * x[i]
		}
		return c / float64(m.tokens()) * 1e6, true
	}
	return s.credits / float64(s.tokens) * 1e6, false
}

// priced is whether s says a price: priceCalls calls or more, of more
// than nothing.
func (s *spent) priced() bool {
	return s != nil && s.calls >= priceCalls && s.tokens > 0 && s.credits > 0
}

// creditUnit is a unit of credits, as the Routing page tells one
// (CREDIT_UNIT in plugins/routing/client.js).
var creditUnit = lazyre.New(`(?i)credit|积分|^pts$|^points?$`)

// cycleStarts keeps the credit windows of each card and their starts.
// A card's complete window list supplies the scope of pooled windows.
type cycleStarts struct {
	cards    map[string][]creditCard
	models   map[[2]string]modelCycleStarts
	earliest time.Time
}

type creditCard struct {
	quota  provider.SubscriptionQuota
	starts []time.Time // parallel to quota.Windows
}

type modelCycleStarts struct {
	key, account map[string]time.Time
	earliest     time.Time
}

// since selects the latest applicable start on the answering account or
// key, else the earliest such start among this provider's cards.
func (c cycleStarts) since(prov, key, account, model string) (time.Time, bool) {
	pm := [2]string{prov, model}
	starts, ok := c.models[pm]
	if !ok {
		cards := c.cards[prov]
		if len(cards) == 0 {
			return time.Time{}, false
		}
		starts = modelCycleStarts{key: map[string]time.Time{}, account: map[string]time.Time{}}
		for _, card := range cards {
			q := card.quota
			var start time.Time
			for i, at := range card.starts {
				if at.After(start) && q.Windows[i].CountsIn(q.Windows, model) {
					start = at
				}
			}
			if start.IsZero() {
				continue
			}
			if q.Key != "" {
				starts.key[q.Key] = start
			} else {
				starts.account[strings.ToLower(q.User)] = start
			}
			if starts.earliest.IsZero() || start.Before(starts.earliest) {
				starts.earliest = start
			}
		}
		c.models[pm] = starts
	}
	if key != "" {
		if t, ok := starts.key[key]; ok {
			return t, true
		}
	} else if t, ok := starts.account[strings.ToLower(account)]; ok {
		return t, true
	}
	return starts.earliest, !starts.earliest.IsZero()
}

// creditStarts records the start of each limiting credit window with a
// known start before now (StartsAt, else Bounds from its reset and span).
func creditStarts(qs []provider.SubscriptionQuota, now time.Time) cycleStarts {
	out := cycleStarts{
		cards:  map[string][]creditCard{},
		models: map[[2]string]modelCycleStarts{},
	}
	for _, q := range qs {
		if q.Error != "" || (q.User == "" && q.Key == "") || q.Provider == "" {
			continue
		}
		readAt := now
		if q.ReadAt != nil && !q.ReadAt.After(now) {
			readAt = *q.ReadAt
		}
		var starts []time.Time
		for i, w := range q.Windows {
			if w.Aside || w.Unlimited || w.Limit <= 0 || !creditUnit.MatchString(strings.TrimSpace(w.Unit)) {
				continue
			}
			var at time.Time
			if w.StartsAt != nil {
				at = *w.StartsAt
			} else if b, _, ok := w.Bounds(readAt); ok {
				at = b
			}
			if at.IsZero() || !at.Before(now) {
				continue
			}
			if starts == nil {
				starts = make([]time.Time, len(q.Windows))
			}
			starts[i] = at
			if out.earliest.IsZero() || at.Before(out.earliest) {
				out.earliest = at
			}
		}
		if starts != nil {
			out.cards[q.Provider] = append(out.cards[q.Provider], creditCard{quota: q, starts: starts})
		}
	}
	return out
}

// creditCards is the cards creditStarts reads: the Usage page's as last
// read, no vendor asked. Tests set their own.
var creditCards = func(now time.Time) []provider.SubscriptionQuota {
	return provider.WithWindowStarts(provider.CachedCards(now), now)
}

// spentOn is what each provider's calls said they cost together, every
// model's (the "" model of prices).
func spentOn(prices map[[2]string]*spent) map[string]*spent {
	out := map[string]*spent{}
	for pm, s := range prices {
		o := out[pm[0]]
		if o == nil {
			o = &spent{}
			out[pm[0]] = o
		}
		o.credits += s.credits
		o.tokens += s.tokens
		o.calls += s.calls
	}
	return out
}

func sumGroupTokens(now time.Time) groupTokens {
	loc := now.Location()
	y, m, d := now.Date()
	first := time.Date(y, m, d-(groupTokenDays-1), 0, 0, 0, 0, loc)
	out := groupTokens{Days: make([]string, groupTokenDays), Groups: map[string][]int64{}}
	index := make(map[string]int, groupTokenDays)
	for i := range groupTokenDays {
		day := time.Date(y, m, d-(groupTokenDays-1)+i, 0, 0, 0, 0, loc).Format(time.DateOnly)
		out.Days[i] = day
		index[day] = i
	}
	renamed := provider.UsageRenames()
	starts := creditStarts(creditCards(now), now)
	// read back to the earliest cycle's start, at most priceDays
	from := first
	if !starts.earliest.IsZero() && starts.earliest.Before(from) {
		from = starts.earliest
	}
	if floor := now.AddDate(0, 0, -priceDays); from.Before(floor) {
		from = floor
	}
	days14 := map[[2]string]*spent{} // provider, model → what its calls said they cost in the 14 days
	cycle := map[[2]string]*spent{}  // the same since each call's account's cycle began
	costs := map[[2]string]*spent{}  // provider, model → what its calls cost at API prices, in the 14 days
	costOf := usage.APICoster()
	mix := map[string]map[[2]string]tokenMix{} // group → provider, model → its tokens
	usage.Visit(from, func(r usage.Record) {
		n := int64(r.Input) + int64(r.Output)
		if r.HandedOn || r.IsRejected() || n <= 0 {
			return
		}
		// by who answered, under the id it has now, as a card is
		pm := [2]string{renamed.Own(r.Provider, r.Time), r.Model}
		if r.Credits != nil && *r.Credits >= 0 && r.Status < 400 {
			if !r.Time.Before(first) {
				addSpent(days14, pm, *r.Credits, mixOf(r))
			}
			if at, ok := starts.since(pm[0], r.ProviderKeyID, r.Account(), r.Model); ok && !r.Time.Before(at) {
				addSpent(cycle, pm, *r.Credits, mixOf(r))
			}
		}
		if r.Time.Before(first) {
			return // read for its price only
		}
		if r.Status < 400 {
			if usd, ok := costOf(r); ok {
				addSpent(costs, pm, usd, mixOf(r))
			}
		}
		id, ok := savingGroupOf(r.Requested)
		if !ok {
			return
		}
		if mix[id] == nil {
			mix[id] = map[[2]string]tokenMix{}
		}
		m := mix[id][pm]
		m.plus(mixOf(r))
		mix[id][pm] = m
		i, ok := index[r.Time.In(loc).Format(time.DateOnly)]
		if !ok {
			return // before the first day, or a clock ahead of today
		}
		days := out.Groups[id]
		if days == nil {
			days = make([]int64, groupTokenDays)
			out.Groups[id] = days
		}
		days[i] += n
	})
	models := groupModels()
	out.Rates = groupRates(models, pricesOf(cycle, days14), mix, true)
	out.Costs = groupRates(models, costs, mix, false)
	return out
}

func addSpent(m map[[2]string]*spent, pm [2]string, credits float64, t tokenMix) {
	s := m[pm]
	if s == nil {
		s = &spent{}
		m[pm] = s
	}
	s.add(credits, t)
}

// pricesOf is each provider's model's price: since its cycle began when
// that has priceCalls calls, else the groupTokenDays days'. A provider's
// average (spentOn) adds up what each of its models got here.
func pricesOf(cycle, days14 map[[2]string]*spent) map[[2]string]*spent {
	out := map[[2]string]*spent{}
	for pm, s := range days14 {
		out[pm] = s
	}
	for pm, s := range cycle {
		if s.priced() || out[pm] == nil {
			out[pm] = s
		}
	}
	return out
}

// groupModels is each group's models by provider, as routing finds its
// members now (a group in it, its members too), by group id.
func groupModels() map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for _, g := range provider.Groups() {
		_, ms, ok := provider.FindGroup(g.Ref())
		if !ok {
			continue
		}
		by := map[string][]string{}
		for _, m := range ms {
			if !slices.Contains(by[m.Provider.ID], m.Model) {
				by[m.Provider.ID] = append(by[m.Provider.ID], m.Model)
			}
		}
		out[g.ID] = by
	}
	return out
}

// groupRates is groupRate for each group and provider with a model of
// a measured price (priceCalls or more calls that said theirs, of more
// than nothing). With providerAverage, providers that reported credits
// can fall back to their average (or 0 for too few calls). A model whose
// calls fit prices by token kind is told at the group's own mix.
func groupRates(
	models map[string]map[string][]string,
	prices map[[2]string]*spent,
	mix map[string]map[[2]string]tokenMix,
	providerAverage bool,
) map[string]map[string]groupRate {
	out := map[string]map[string]groupRate{}
	var whole map[string]*spent
	if providerAverage {
		whole = spentOn(prices)
	}
	for id, by := range models {
		for prov, ms := range by {
			type one struct {
				model string
				perM  float64
				calls int
				use   int64
				fit   bool
			}
			var has []one
			var use int64
			for _, m := range ms {
				s := prices[[2]string{prov, m}]
				if !s.priced() {
					continue
				}
				t := mix[id][[2]string{prov, m}]
				o := one{model: m, calls: s.calls, use: t.tokens()}
				o.perM, o.fit = s.perM(t)
				has = append(has, o)
				use += o.use
			}
			if len(has) == 0 {
				all := whole[prov]
				if all == nil || all.calls == 0 {
					continue // its calls say no price: not a provider of credits
				}
				if out[id] == nil {
					out[id] = map[string]groupRate{}
				}
				r := groupRate{Models: slices.Clone(ms), Calls: all.calls, Average: true}
				if all.priced() {
					r.PerM = all.credits / float64(all.tokens) * 1e6
				}
				out[id][prov] = r
				continue
			}
			sort.SliceStable(has, func(a, b int) bool { return has[a].use > has[b].use })
			r := groupRate{ByUse: use > 0}
			for _, o := range has {
				if r.ByUse {
					r.PerM += o.perM * float64(o.use) / float64(use)
					if o.use == 0 {
						continue // weighs nothing: not one it is of
					}
				} else {
					r.PerM += o.perM / float64(len(has))
				}
				r.Models = append(r.Models, o.model)
				r.Calls += o.calls
				r.Fit = r.Fit || o.fit
			}
			if out[id] == nil {
				out[id] = map[string]groupRate{}
			}
			out[id][prov] = r
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func groupTokensRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage/groups", func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, groupTokenUse(usage.Clock()))
	})
}
