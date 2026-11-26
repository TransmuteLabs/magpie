package gui

import (
	"context"
	"slices"
	"testing"

	"github.com/yetone/magpie/internal/routes"
)

// The routings JS gateway plugins serve come with the state, the Routing
// page's groups and the Plugins page's list, each a list: only Settings'
// read carried them, so a picker drawn from the state read after a change
// offered none (guhailin3 on X, #6026).
func TestJSRoutingsComeWithEveryRead(t *testing.T) {
	sandboxHome(t)
	state, groups, plugins := state(), groupsState(), pluginsState(context.Background(), nil)
	check := func(name string, options, legacy []routes.Option) {
		t.Helper()
		if len(options) == 0 || legacy == nil || !slices.Equal(legacy, pluginRoutingOptions(options)) {
			t.Errorf("%s: options = %+v, compatibility list = %+v", name, options, legacy)
		}
	}
	check("state", state.RoutingOptions, state.JSRoutings)
	check("groups", groups.RoutingOptions, groups.JSRoutings)
	check("plugins", plugins.RoutingOptions, plugins.JSRoutings)
}
