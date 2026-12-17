package agent

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/yetone/magpie/internal/agentplug"
	"github.com/yetone/magpie/internal/edit"
)

// Claude Desktop on a gateway shows, at the foot of its sidebar and atop
// its account menu, the user's name and the provider's label: "yetone ·
// Gateway" (2.7032 on magpie's profile). The name is this computer's login
// name (os.userInfo().username; a static key has no identity of its own),
// and no key of the profile sets it. The label is the profile's
// deploymentDisplayName ("Overrides the provider label shown in the sidebar
// footer, user-menu header, and connection-error banner"; 3p only, 1 to 60
// characters, trimmed, Desktop 1.24012 and later), "Gateway" without one.
// So a computer of several on magpie tells itself apart by that label
// (YUZZ on Discord, as Codex's account name did): "yetone · YUZZ 的 Mac
// Studio", seen in a run of Desktop 2.7032 with --user-data-dir. It is
// shown in the window alone: Desktop puts it in no request, its prompts
// included (Cowork's accountName is undefined in 3p mode).

// desktopNameKey is where the Display name field keeps the label it was
// given, for a profile written after it: "" for Desktop's own.
const desktopNameKey = "claude-desktop.name"

// desktopLabel is the label Desktop shows with no deploymentDisplayName,
// its gateway's, in English only (Desktop's gateway window has no other
// language; see app.js's ag-desktop-lang).
const desktopLabel = "Gateway"

// desktopNameMax is the most deploymentDisplayName may hold, in UTF-16
// units as Desktop's schema counts them (max(60) on a JavaScript string):
// one longer fails it.
const desktopNameMax = 60

// desktopNameField is Claude Desktop's Display name, under Advanced in its
// settings: deploymentDisplayName in magpie's profile, in every set of
// Desktop's folders on magpie. The profile is where it lives once written:
// the field reads it from there, one the user set in Desktop's own window
// (Configure Third-Party Inference) included, and setting it writes that
// key alone, every other key left as it is; empty takes it out, for
// Desktop's own label. With no profile yet it is kept for the next connect
// (desktopNameKey, desktopOn). A profile of the user's own that Desktop
// applies instead (desktopAppliedGateway) is theirs and gets nothing. It
// is the user's own (Own): Disconnect keeps it with the profile (#2035),
// and a profile switched on again has it back. Desktop reads it as it
// starts. `magpie claude-desktop display_name <name>` sets it too.
func desktopNameField(ps []desktopPaths) Field {
	return Field{
		Key: "display_name", Label: "display name", Quiet: true, Own: true,
		Setting: &agentplug.Setting{
			Key: "display_name", Type: "text", Default: desktopLabel, Advanced: true,
			File: desktopProfileID + ".json", Path: "deploymentDisplayName",
			Label: "Display name",
			Labels: map[string]string{
				"zh":    "显示名称",
				"zh-TW": "顯示名稱",
				"ja":    "表示名",
				"de":    "Anzeigename",
				"ko":    "표시 이름",
			},
		},
		Get: func() string {
			for _, p := range desktopRead(ps) {
				if !desktopWired(p) {
					continue
				}
				// a profile that can't be read is unknown: the name kept for it
				if _, err := desktopReadFields(p.prof); err != nil {
					break
				}
				n, _ := edit.GetJSON(p.prof, "deploymentDisplayName")
				return strings.TrimSpace(n)
			}
			return stashShared()[desktopNameKey]
		},
		Set: func(v string) error {
			v = strings.TrimSpace(v)
			if strings.ContainsFunc(v, unicode.IsControl) {
				return fmt.Errorf("display name: one line of text, not %q", v)
			}
			if n := len(utf16.Encode([]rune(v))); n > desktopNameMax {
				return fmt.Errorf("display name: Claude Desktop takes up to %d characters, not %d", desktopNameMax, n)
			}
			return desktopSettingsAction(ps, nil, func(draft *desktopDraft) error {
				for _, p := range ps {
					wired, err := draft.wired(p)
					if err != nil {
						return err
					}
					if !wired {
						continue
					}
					fields, err := draft.fields(p.prof)
					if err != nil {
						return err
					}
					if v != "" {
						err = draft.patch(p.prof, []edit.KV{{Path: "deploymentDisplayName", Value: v}})
					} else if fields["deploymentDisplayName"] != nil {
						err = draft.patch(p.prof, nil, "deploymentDisplayName")
					}
					if err != nil {
						return err
					}
				}
				draft.saved[desktopNameKey] = v
				return nil
			})
		},
	}
}
