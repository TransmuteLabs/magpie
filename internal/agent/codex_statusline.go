package agent

// Codex's status line (openai/codex, PR #18135): a footer under the
// composer drawn by an MCP tool whose server is in [mcp_servers] and
// whose feature flag, features.mcp_status_line, is true. Codex 0.167's
// schema has both; earlier Codexes reject an unknown [features] key with
// "invalid type: map, expected a boolean" only for a table (bools are
// read and ignored), and ignore unknown keys under [tui], so gating the
// offer on Codex >= codexStatusFrom keeps older Codexes from seeing an
// unused footer setting while a downgrade stays readable.
//
// magpie registers itself as the MCP server "magpie-statusline", running
// `magpie statusline --codex` over stdio, and picks it in
// [tui.status_line_provider]. The server reads the running magpie's
// cached quota/balance for the account that last answered (the same
// snapshot Claude Code's status line reads) and never starts a gateway or
// talks to a vendor.

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/extension"
	builtincodex "github.com/yetone/magpie/internal/extension/builtin/codex"
	"github.com/yetone/magpie/internal/filememo"
	sdk "github.com/yetone/magpie/pkg/extension"
)

const (
	codexStatusFlagKey = "codex.statusline.flag"
	// codexStatusFrom is the first Codex CLI release whose TUI draws a
	// provider's footer.
	codexStatusFrom = "0.171.0-alpha.12"
)

// codexStatusParsed, when set (tests), is told of each decode.
var codexStatusParsed func()

// codexStatusRead is config.toml's status line keys, read again only when
// the file changed. Each look decoded the whole file and kept its text: on
// a real Codex history (~11k [projects] tables, 1.5 MB) that was ~10 MB of
// garbage on every window poll that asked for Codex's values, and the
// file's 1.5 MB held for good, for a few keys (#2278).
func codexStatusRead(path string) builtincodex.StatusLineState {
	s, err := filememo.ReadNow("codex status line", path, func(b []byte) (builtincodex.StatusLineState, error) {
		if codexStatusParsed != nil {
			codexStatusParsed()
		}
		return builtincodex.ReadStatusLine(edit.TrimBOM(b)), nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		if codexStatusParsed != nil {
			codexStatusParsed()
		}
		return builtincodex.ReadStatusLine(nil) // no file: nothing of the user's in the way
	}
	if err != nil {
		return builtincodex.StatusLineState{}
	}
	return s
}

// codexStatusDraws says whether a Codex CLI here draws a provider's
// footer.
func codexStatusDraws(at place) bool {
	for _, r := range codexReaders(at) {
		if r.Kind == "cli" && r.Version != "" && !Newer(codexStatusFrom, r.Version) {
			return true
		}
	}
	return false
}

// codexStatusField is the statusline switch of Codex's config.toml at
// path; here says the Codex is this computer's (not a distro's).
func codexStatusField(at place, path string, here bool) Field {
	flagKey := at.key(codexStatusFlagKey)
	return Field{
		Key: "statusline", Label: "status line", Quiet: true, Switch: true,
		Get: func() string {
			if codexStatusRead(path).Owned() {
				return "on"
			}
			return ""
		},
		Set: func(value string) error {
			switch value {
			case "", "off", "on":
			default:
				return fmt.Errorf("status line is on or off, not %q", value)
			}
			before := peek(flagKey)
			options := builtincodex.StatusLineOptions{
				Enable: value == "on", Local: here, OwnedFlag: before[flagKey] != "",
				NativePath: at.native(path), InstallCommand: claudeStatusExe,
			}
			var ownedFlag bool
			err := extension.ApplyLinkedAgentPlan(options, func(options builtincodex.StatusLineOptions, settings sdk.ActionSettings) (sdk.AgentPlan, error) {
				plan, after, err := builtincodex.PlanStatusLine(options, settings)
				ownedFlag = after
				return plan, err
			}, extension.LinkedActionFile{Name: builtincodex.GlobalConfigFile, Path: path})
			if err != nil {
				return err
			}
			if ownedFlag && !options.OwnedFlag {
				stash(map[string]string{flagKey: "1"})
			} else if !ownedFlag {
				forgetValues(before)
			}
			return nil
		},
		Options: func(map[string]string) []Option {
			if !here {
				return nil
			}
			state := codexStatusRead(path)
			if !state.Owned() && (!state.Free() || !codexStatusDraws(at)) {
				return nil
			}
			return []Option{{Value: "on", Note: "the remaining quota or balance of the account in use, under Codex's prompt"}}
		},
	}
}
