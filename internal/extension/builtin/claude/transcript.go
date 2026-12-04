package claude

import (
	"bytes"
	"encoding/json"

	"github.com/yetone/magpie/internal/sessionformat"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func TranscriptRecord(line []byte, messageID string, spokenOnly bool, emit func(bool, sdk.SessionSourcePart) bool) bool {
	if !bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"type":"assistant"`)) {
		return true
	}
	var entry struct {
		Type         string          `json:"type"`
		IsMeta       bool            `json:"isMeta"`
		Entrypoint   string          `json:"entrypoint"`
		TurnOrigin   string          `json:"turnOrigin"`
		PromptSource string          `json:"promptSource"`
		Origin       json.RawMessage `json:"origin"`
		Message      struct {
			ID      string                       `json:"id"`
			Model   string                       `json:"model"`
			Content sessionformat.TranscriptText `json:"content"`
		} `json:"message"`
	}
	entry.Message.Content.SpokenOnly = spokenOnly
	if json.Unmarshal(line, &entry) != nil {
		return true
	}
	switch entry.Type {
	case "user":
		if entry.IsMeta {
			return true
		}
	case "assistant":
		if messageID != "" && entry.Message.ID != messageID {
			return true
		}
	default:
		return true
	}
	content := &entry.Message.Content
	var parts []sdk.SessionSourcePart
	if spokenOnly {
		parts = content.SpokenParts(entry.Type)
	} else {
		parts = transcriptParts(content.Raw, entry.Type)
	}
	var by string
	if entry.Type == "user" {
		by = ccBy(entry.Entrypoint, entry.TurnOrigin, entry.PromptSource, ccOriginKind(entry.Origin))
	}
	for _, part := range parts {
		if part.Role == "user" {
			part.By = by
		}
		if part.Role == "assistant" && entry.Message.Model != "<synthetic>" {
			part.Model = entry.Message.Model
		}
		if !emit(entry.Type == "user", part) {
			return false
		}
	}
	return true
}

func transcriptParts(raw json.RawMessage, role string) []sdk.SessionSourcePart {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []sdk.SessionSourcePart{sessionformat.TextPart(role, text)}
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
		Content  json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var parts []sdk.SessionSourcePart
	for _, block := range blocks {
		switch block.Type {
		case "text":
			parts = append(parts, sessionformat.TextPart(role, block.Text))
		case "thinking":
			parts = append(parts, sdk.SessionSourcePart{Role: role, Kind: "thinking", Text: block.Thinking})
		case "tool_use":
			parts = append(parts, sdk.SessionSourcePart{Role: role, Kind: "tool_use", Name: block.Name, Text: sessionformat.Pretty(block.Input)})
		case "tool_result":
			parts = append(parts, sdk.SessionSourcePart{Role: "tool", Kind: "tool_result", Text: sessionformat.ResultText(block.Content)})
		case "image":
			parts = append(parts, sdk.SessionSourcePart{Role: role, Kind: "image", Text: "[image]"})
		}
	}
	return parts
}

// ccBy is what wrote a Claude Code user line, "" for a person or a line
// that doesn't say. turn is the line's turnOrigin, origin its
// origin.kind, prompt its promptSource and entry its entrypoint.
//
// A turnOrigin or origin of "human" is a person's, and any other but
// "sdk" a program's own (scheduled, peer, task_notification,
// auto_continuation, host_synthetic, system). "sdk" says only that the
// turn came in through the SDK, as an app's chat does too (Zed's
// external agent and others start Claude Code as sdk-ts), so it is
// decided by the entrypoint, as a line older than turnOrigin is: a
// headless `claude -p` (sdk-cli), Claude Code serving MCP (mcp) and its
// GitHub Action are programs; the CLI, the desktop app and an SDK app
// (sdk-ts, sdk-py) are read as a person.
func ccBy(entry, turn, prompt, origin string) string {
	switch {
	case turn == "human", origin == "human":
		return ""
	case turn != "" && turn != "sdk" && turn != "unknown":
		return turn
	case origin != "":
		return origin
	case prompt == "system":
		return prompt
	}
	switch entry {
	case "sdk-cli", "mcp", "claude-code-github-action":
		return entry
	}
	return ""
}

// ccOriginKind is a Claude Code line's origin.kind, "" when it has none
// or it isn't an object.
func ccOriginKind(raw json.RawMessage) string {
	var o struct {
		Kind string `json:"kind"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &o) != nil {
		return ""
	}
	return o.Kind
}
