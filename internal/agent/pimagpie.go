package agent

import "github.com/yetone/magpie/internal/lazyre"

// piMagpieExt matches a Pi package source for the pi-magpie extension:
// npm:pi-magpie, npm:pi-magpie@0.1.6, or a path or git source ending in it.
var piMagpieExt = lazyre.New(`(^|[:/\\])pi-magpie(@[^/\\]*)?(#.*)?$`)

// piMagpieInstalled says Pi's settings.json lists the pi-magpie extension
// in "packages". It serves provider "magpie" from magpie's live catalog,
// and warns at every start while models.json also names providers.magpie:
// that block gives every model one baseUrl and a frozen list. A settings
// file that can't be read is unknown, so not installed.
func piMagpieInstalled(settings string) bool {
	return piPackageListed(settings, piMagpieExt.MatchString)
}

func piMagpieSettings(raw []byte) bool {
	return piPackageInSettings(raw, piMagpieExt.MatchString)
}
