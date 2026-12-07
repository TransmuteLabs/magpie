package routes

import "maps"

// PlanPreview uses a private copy of each stateful pool it reaches. The
// copy advances within one serial plan, including when two members use
// one pool.
type PlanPreview struct {
	catalog  *Catalog
	snapshot *Catalog
	copied   map[string]bool
	plugin   bool
}

func (c *Catalog) NewPlanPreview() *PlanPreview {
	return &PlanPreview{catalog: c, snapshot: NewCatalog(), copied: make(map[string]bool)}
}

// Find leaves plugin strategies uncalled and records that they can affect
// the eventual request.
func (p *PlanPreview) Find(routing string) (Strategy, bool) {
	strategy, served := p.catalog.FindPreview(routing)
	if strategy.Order == nil {
		p.plugin = p.plugin || served
		return strategy, served
	}
	for _, def := range rotation {
		if def.id == routing && def.order != nil {
			strategy.Order = func(pool string, seats []Seat) []int {
				p.copyPool(pool)
				return def.order(p.snapshot, pool, seats)
			}
			break
		}
	}
	return strategy, served
}

func (p *PlanPreview) UsesPlugin() bool { return p.plugin }

func (p *PlanPreview) copyPool(pool string) {
	if p.copied[pool] {
		return
	}
	p.copied[pool] = true
	src, dst := &p.catalog.registered.rotation, &p.snapshot.registered.rotation
	src.Lock()
	defer src.Unlock()
	dst.turns[pool], dst.probes[pool], dst.drains[pool] = src.turns[pool], src.probes[pool], src.drains[pool]
	if round := src.rounds[pool]; round != nil {
		copy := *round
		copy.cur = maps.Clone(round.cur)
		dst.rounds[pool] = &copy
	}
}
