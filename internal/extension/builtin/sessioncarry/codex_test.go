package sessioncarry

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestCodexCarryContextAndAttachments(t *testing.T) {
	const image = "data:image/png;base64,AA=="
	type content struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		ImageURL string `json:"image_url,omitempty"`
	}
	text := func(value string) content { return content{Type: "input_text", Text: value} }
	for _, test := range []struct {
		name   string
		parts  []content
		text   string
		images []string
		skip   bool
	}{
		{name: "system context", parts: []content{text("<environment_context>\n<cwd>/w</cwd>")}, skip: true},
		{name: "instructions", parts: []content{text("# AGENTS.md instructions for /w")}, skip: true},
		{name: "skill", parts: []content{text("<skill>\n<name>x</name>")}, skip: true},
		{name: "interruption", parts: []content{text("<turn_aborted>Interrupted")}, skip: true},
		{name: "shell context", parts: []content{text("<user_shell_command>ls")}, skip: true},
		{name: "subagent context", parts: []content{text("<subagent_notification>{}</subagent_notification>")}, skip: true},
		{name: "file prompt", parts: []content{text(`<file name="/w/red.png"></file>`)}, text: `<file name="/w/red.png"></file>`},
		{name: "pasted HTML", parts: []content{text("<div>pasted</div>")}, text: "<div>pasted</div>"},
		{name: "literal angle", parts: []content{text("<3 thanks")}, text: "<3 thanks"},
		{
			name:   "image with prompt",
			parts:  []content{text("<image name=[Image #1]>"), {Type: "input_image", ImageURL: image}, text("</image>"), text("what colour is this")},
			text:   "what colour is this",
			images: []string{image},
		},
		{
			name:  "audio wrappers",
			parts: []content{text("<audio name=[Audio #1]>"), text("</audio>"), text("a follow-up")},
			text:  "a follow-up",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			line, err := json.Marshal(map[string]any{
				"type":    "response_item",
				"payload": map[string]any{"type": "message", "role": "user", "content": test.parts},
			})
			if err != nil {
				t.Fatal(err)
			}
			items, err := codexCarryItems(t.Context(), strings.NewReader(string(line)+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			if test.skip {
				if len(items) != 0 {
					t.Fatalf("carried Codex context: %+v", items)
				}
				return
			}
			if len(items) != 1 || items[0].Kind != "user" || items[0].Text != test.text || !slices.Equal(items[0].Images, test.images) {
				t.Fatalf("carried %+v, want user text %q and images %v", items, test.text, test.images)
			}
		})
	}
}
