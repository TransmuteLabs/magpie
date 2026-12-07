package routes

import "github.com/yetone/magpie/internal/provider"

var rotation = [...]struct {
	id, name string
	strategy Strategy
	order    func(*Catalog, string, []Seat) []int
}{
	{provider.Ordered, "In order", Ordered, nil},
	{provider.Rotate, "In turn", Strategy{}, (*Catalog).rotate},
	{provider.LeastUsed, "Least used first", LeastUsed, nil},
	{provider.Pace, "Use before expiry", Pace, nil},
	{provider.Weighted, "By weight", Strategy{}, (*Catalog).weighted},
	{provider.FreeFirst, "Free first", FreeFirst, nil},
	{provider.Fastest, "Speed first", Strategy{BySpeed: true}, (*Catalog).fastest},
	{provider.Cheapest, "Cheapest first", Cheapest, nil},
	{provider.Drain, "Until used up", Strategy{Exact: true}, (*Catalog).drain},
	{provider.PaceDrain, "Before expiry, one by one", Strategy{ByUse: true, Exact: true}, (*Catalog).paceDrain},
	{provider.FreeExpiring, "Free quota by expiry", FreeExpiring, nil},
	{provider.FreeCheapest, "Free, then cheapest", FreeCheapest, nil},
	{provider.SmallFirst, "Small context first", SmallFirst, nil},
}

func RotationOptions() []Option {
	options := make([]Option, 0, len(rotation))
	for _, definition := range rotation {
		options = append(options, Option{ID: definition.id, Name: definition.name})
	}
	return options
}

// RegisterRotation binds the built-in strategies to this catalog's state.
func (c *Catalog) RegisterRotation() (remove func()) {
	entries := make([]*registration, 0, len(rotation))
	for _, definition := range rotation {
		strategy := definition.strategy
		if order := definition.order; order != nil {
			strategy.Order = func(pool string, seats []Seat) []int { return order(c, pool, seats) }
		}
		entries = append(entries, &registration{
			option: Option{ID: definition.id, Name: definition.name}, strategy: strategy, preview: true,
		})
	}
	return c.register(entries)
}
