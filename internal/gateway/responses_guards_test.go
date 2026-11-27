package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

var p04GuardRun atomic.Int64

// wasHasSealedAgentMessage is the unguarded fe30ae41b implementation used to
// verify exact parity on escaped, duplicate, case-folded, and malformed JSON.
func wasHasSealedAgentMessage(body []byte) bool {
	var request map[string]json.RawMessage
	if decodeJSONView(body, &request) != nil {
		return false
	}
	items, isList := inputList(request["input"])
	if !isList {
		return false
	}
	for _, raw := range items {
		var item struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if decodeJSONView(raw, &item) != nil || item.Type != "agent_message" {
			continue
		}
		for _, content := range elementsOf(trimJSON(item.Content)) {
			var part struct {
				Type             string `json:"type"`
				EncryptedContent string `json:"encrypted_content"`
			}
			if decodeJSON(content, &part) == nil && part.Type == "encrypted_content" && nativeSealedAgentPayload.MatchString(part.EncryptedContent) {
				return true
			}
		}
	}
	return false
}

// wasOrphanedToolOutputs is the unguarded fe30ae41b implementation used to
// verify exact parity on escaped, duplicate, case-folded, and malformed JSON.
func wasOrphanedToolOutputs(body []byte) []byte {
	var q map[string]json.RawMessage
	if decodeJSONView(body, &q) != nil {
		return body
	}
	input, isList := inputList(q["input"])
	if !isList {
		return body
	}
	changed := false
	out := make([]json.RawMessage, 0, len(input))
	var pending []json.RawMessage
	inCalls, hadResults := false, false
	flush := func() {
		out = append(out, pending...)
		pending = nil
	}
	for _, raw := range input {
		var item struct {
			Type   string          `json:"type"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
		}
		if decodeJSONView(raw, &item) != nil {
			flush()
			inCalls = false
			out = append(out, raw)
			continue
		}
		isOutput := item.Type == "function_call_output" || item.Type == "custom_tool_call_output"
		if !isOutput || item.CallID != "" {
			switch item.Type {
			case "function_call", "custom_tool_call", "tool_search_call":
				if hadResults {
					flush()
				}
				inCalls, hadResults = true, false
			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				hadResults = true
			default:
				flush()
				inCalls = false
			}
			out = append(out, raw)
			continue
		}
		text, images, _ := toolOutput(item.Output)
		content := []map[string]any{}
		if text != "" {
			content = append(content, map[string]any{"type": "input_text", "text": text})
		}
		for _, image := range images {
			content = append(content, map[string]any{"type": "input_image", "detail": responsesDetail(image.Detail), "image_url": dataURL(image)})
		}
		if len(content) == 0 {
			content = append(content, map[string]any{"type": "input_text", "text": "Tool result received."})
		}
		message, _ := marshalPlain(map[string]any{"type": "message", "role": "user", "content": content})
		if inCalls {
			pending = append(pending, message)
		} else {
			out = append(out, message)
		}
		changed = true
	}
	flush()
	if !changed {
		return body
	}
	q["input"], _ = marshalPlain(out)
	encoded, err := marshalPlain(q)
	if err != nil {
		return body
	}
	return encoded
}

func TestHasSealedAgentMessageParity(t *testing.T) {
	const sealed = `{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}`
	cases := []struct {
		name string
		body string
		want bool
	}{
		{name: "empty", body: ``, want: false},
		{name: "empty_object", body: `{}`, want: false},
		{name: "null_root", body: `null`, want: false},
		{name: "array_root", body: `["agent_message","encrypted_content","gAAAAASealedPayload=="]`, want: false},
		{name: "string_input", body: `{"input":"agent_message encrypted_content gAAAAASealedPayload=="}`, want: false},
		{name: "null_input", body: `{"input":null}`, want: false},
		{name: "ordinary_chat", body: `{"model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello \u003cworld\u003e \u0026 \u4f60\u597d"}]}]}`, want: false},
		{name: "reasoning_only_sealed_payload", body: `{"input":[{"type":"reasoning","encrypted_content":"gAAAAASealedPayload=="}]}`, want: false},
		{name: "plain_agent_message_only", body: `{"input":[{"type":"agent_message","content":[{"type":"input_text","text":"Message Type: NEW_TASK\nPayload:\nwork"}]}]}`, want: false},
		{name: "plain_agent_plus_reasoning_sealed", body: `{"input":[{"type":"agent_message","content":[{"type":"input_text","text":"plain \u003ctask\u003e"}]},{"type":"reasoning","encrypted_content":"gAAAAASealedPayload=="}]}`, want: false},
		{name: "prose_agent_message_plus_reasoning_sealed", body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"mention \"agent_message\" here"}]},{"type":"reasoning","encrypted_content":"gAAAAASealedPayload=="}]}`, want: false},
		{name: "agent_message_scalar_content", body: `{"input":[{"type":"agent_message","content":"encrypted_content gAAAAASealedPayload=="}]}`, want: false},
		{name: "agent_message_bad_payload_prefix_only", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAA"}]}]}`, want: false},
		{name: "agent_message_bad_payload_chars", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAA!bad"}]}]}`, want: false},
		{name: "sealed_match", body: `{"model":"gpt-5.5","input":[` + sealed + `]}`, want: true},
		{name: "sealed_after_non_object_items", body: `{"input":[null,123,"str",[],` + sealed + `]}`, want: true},
		{name: "escaped_input_key", body: `{"i\u006eput":[` + sealed + `]}`, want: true},
		{name: "escaped_item_type_key", body: `{"input":[{"\u0074ype":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_item_content_key", body: `{"input":[{"type":"agent_message","con\u0074ent":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_agent_message_value", body: `{"input":[{"type":"agent\u005fmessage","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_agent_message_first_char", body: `{"input":[{"type":"\u0061gent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_part_type_value", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted\u005fcontent","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_part_key", body: `{"input":[{"type":"agent_message","content":[{"\u0074ype":"encrypted_content","encrypted\u005fcontent":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_payload_g", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"\u0067AAAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_payload_A", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"g\u0041AAAASealedPayload=="}]}]}`, want: true},
		{name: "escaped_payload_tail", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAA\u0053ealedPayload=="}]}]}`, want: true},
		{name: "case_folded_item_and_part_keys", body: `{"input":[{"TYPE":"agent_message","CONTENT":[{"TYPE":"encrypted_content","ENCRYPTED_CONTENT":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "uppercase_top_level_INPUT_ignored", body: `{"INPUT":[` + sealed + `]}`, want: false},
		{name: "dup_top_input_last_empty", body: `{"input":[` + sealed + `],"input":[]}`, want: false},
		{name: "dup_top_input_last_sealed", body: `{"input":[],"input":[` + sealed + `]}`, want: true},
		{name: "dup_top_input_escaped_last_empty", body: `{"input":[` + sealed + `],"i\u006eput":[]}`, want: false},
		{name: "dup_top_input_escaped_last_sealed", body: `{"input":"not-a-list","i\u006eput":[` + sealed + `]}`, want: true},
		{name: "dup_item_type_last_wins_match", body: `{"input":[{"type":"message","type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "dup_item_type_last_wins_miss", body: `{"input":[{"type":"agent_message","type":"message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: false},
		{name: "dup_item_type_case_folded_null_keeps_match", body: `{"input":[{"TYPE":"agent_message","type":null,"content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "dup_item_content_last_wins_match", body: `{"input":[{"type":"agent_message","content":"text","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: true},
		{name: "dup_item_content_last_null_miss", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload=="}],"content":null}]}`, want: false},
		{name: "dup_part_type_last_wins_miss", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","type":"input_text","encrypted_content":"gAAAAASealedPayload=="}]}]}`, want: false},
		{name: "dup_part_payload_last_null_keeps_match", body: `{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"gAAAAASealedPayload==","ENCRYPTED_CONTENT":null}]}]}`, want: true},
		{name: "malformed_plain", body: `not json`, want: false},
		{name: "malformed_with_markers", body: `{"input":[` + sealed, want: false},
		{name: "malformed_trailing_tokens", body: `{"input":[` + sealed + `]} trailing`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.body)
			oldGot := wasHasSealedAgentMessage(raw)
			newGot := hasSealedAgentMessage(raw)
			if newGot != oldGot || newGot != tc.want {
				t.Fatalf("hasSealedAgentMessage = %v, old = %v, want %v for %s", newGot, oldGot, tc.want, tc.body)
			}
		})
	}
}

func TestOrphanedToolOutputsParity(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		changed bool
	}{
		{name: "empty", body: ``, changed: false},
		{name: "empty_object", body: `{}`, changed: false},
		{name: "null_root", body: `null`, changed: false},
		{name: "array_root", body: `["function_call_output"]`, changed: false},
		{name: "string_input", body: `{"input":"function_call_output"}`, changed: false},
		{name: "null_input", body: `{"input":null}`, changed: false},
		{name: "ordinary_chat", body: `{"model":"fake/m1","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello \u003cworld\u003e \u0026 \u4f60\u597d"}]}]}`, changed: false},
		{name: "prose_mentioning_output_type", body: `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"mention \"function_call_output\" and \"custom_tool_call_output\""}]}]}`, changed: false},
		{name: "paired_function_call_output", body: `{"input":[{"type":"function_call_output","call_id":"call_1","output":"line 1\n\"quoted\"\u003c"}]}`, changed: false},
		{name: "paired_custom_tool_call_output", body: `{"input":[{"type":"custom_tool_call_output","call_id":"cc_1","output":"ok"}]}`, changed: false},
		{name: "tool_search_output_without_call_id", body: `{"input":[{"type":"tool_search_output","output":"ok"}]}`, changed: false},
		{name: "orphan_function_call_output_missing_id", body: `{"input":[{"type":"function_call_output","output":"standalone"}]}`, changed: true},
		{name: "orphan_function_call_output_empty_id", body: `{"input":[{"type":"function_call_output","call_id":"","output":"standalone"}]}`, changed: true},
		{name: "orphan_function_call_output_null_id", body: `{"input":[{"type":"function_call_output","call_id":null,"output":"standalone"}]}`, changed: true},
		{name: "orphan_custom_tool_call_output", body: `{"input":[{"type":"custom_tool_call_output","output":"custom standalone"}]}`, changed: true},
		{name: "orphan_inside_tool_run_flushed_after_paired", body: `{"input":[{"type":"function_call","call_id":"c1","name":"sh","arguments":"{}"},{"type":"function_call_output","output":"notify"},{"type":"function_call_output","call_id":"c1","output":"paired"}]}`, changed: true},
		{name: "orphan_after_non_object_items", body: `{"input":[null,123,"str",[],{"type":"function_call_output","output":"ok"}]}`, changed: true},
		{name: "escaped_input_key", body: `{"i\u006eput":[{"type":"function_call_output","output":"escaped input"}]}`, changed: true},
		{name: "escaped_type_key_orphan", body: `{"input":[{"\u0074ype":"function_call_output","output":"escaped type key"}]}`, changed: true},
		{name: "escaped_type_key_paired", body: `{"input":[{"\u0074ype":"function_call_output","call_id":"c1","output":"paired"}]}`, changed: false},
		{name: "escaped_call_id_key_paired", body: `{"input":[{"type":"function_call_output","call\u005fid":"c1","output":"paired"}]}`, changed: false},
		{name: "escaped_call_id_key_empty", body: `{"input":[{"type":"function_call_output","call\u005fid":"","output":"orphan"}]}`, changed: true},
		{name: "escaped_call_id_value_paired", body: `{"input":[{"type":"function_call_output","call_id":"\u00631","output":"paired"}]}`, changed: false},
		{name: "escaped_function_output_value_suffix", body: `{"input":[{"type":"function_call_\u006futput","output":"orphan"}]}`, changed: true},
		{name: "escaped_function_output_value_prefix", body: `{"input":[{"type":"\u0066unction_call_output","output":"orphan"}]}`, changed: true},
		{name: "escaped_custom_output_value", body: `{"input":[{"type":"custom_tool_call_outpu\u0074","output":"orphan"}]}`, changed: true},
		{name: "escaped_unrelated_key_paired", body: `{"input":[{"type":"function_call_output","call_id":"c1","extra\u005f1":1,"output":"ok"}]}`, changed: false},
		{name: "case_folded_type_orphan", body: `{"input":[{"TYPE":"function_call_output","output":"orphan"}]}`, changed: true},
		{name: "case_folded_type_and_call_id_paired", body: `{"input":[{"TYPE":"function_call_output","CALL_ID":"c1","output":"ok"}]}`, changed: false},
		{name: "uppercase_top_level_INPUT_ignored", body: `{"INPUT":[{"type":"function_call_output","output":"orphan"}]}`, changed: false},
		{name: "dup_top_input_last_empty", body: `{"input":[{"type":"function_call_output","output":"orphan"}],"input":[]}`, changed: false},
		{name: "dup_top_input_last_orphan", body: `{"input":[],"input":[{"type":"function_call_output","output":"orphan"}]}`, changed: true},
		{name: "dup_top_input_escaped_last_empty", body: `{"input":[{"type":"function_call_output","output":"orphan"}],"i\u006eput":[]}`, changed: false},
		{name: "dup_top_input_escaped_last_orphan", body: `{"input":[],"i\u006eput":[{"type":"function_call_output","output":"orphan"}]}`, changed: true},
		{name: "dup_item_type_last_wins_orphan", body: `{"input":[{"type":"message","type":"function_call_output","output":"orphan"}]}`, changed: true},
		{name: "dup_item_type_last_wins_message", body: `{"input":[{"type":"function_call_output","type":"message","output":"not orphan"}]}`, changed: false},
		{name: "dup_item_type_null_keeps_orphan", body: `{"input":[{"TYPE":"function_call_output","type":null,"output":"orphan"}]}`, changed: true},
		{name: "dup_call_id_overwritten_empty", body: `{"input":[{"type":"function_call_output","call_id":"c1","call_id":"","output":"orphan"}]}`, changed: true},
		{name: "dup_call_id_overwritten_non_empty", body: `{"input":[{"type":"function_call_output","call_id":"","call_id":"c1","output":"paired"}]}`, changed: false},
		{name: "dup_call_id_case_folded_overwritten_empty", body: `{"input":[{"type":"function_call_output","CALL_ID":"c1","call_id":"","output":"orphan"}]}`, changed: true},
		{name: "dup_call_id_null_keeps_paired", body: `{"input":[{"type":"function_call_output","call_id":"c1","CALL_ID":null,"output":"paired"}]}`, changed: false},
		{name: "wrong_call_id_json_type_skipped", body: `{"input":[{"type":"function_call_output","call_id":123,"output":"skip"}]}`, changed: false},
		{name: "wrong_type_json_type_skipped", body: `{"input":[{"type":123,"output":"skip"}]}`, changed: false},
		{name: "malformed_plain", body: `not json`, changed: false},
		{name: "malformed_with_output_marker", body: `{"input":[{"type":"function_call_output","output":"x"}`, changed: false},
		{name: "malformed_trailing_tokens", body: `{"input":[{"type":"function_call_output","output":"x"}]} trailing`, changed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.body)
			orig := bytes.Clone(raw)
			oldGot := wasOrphanedToolOutputs(bytes.Clone(raw))
			newGot := orphanedToolOutputs(raw)
			if !bytes.Equal(raw, orig) {
				t.Fatalf("mutated caller buffer for %s", tc.name)
			}
			if !bytes.Equal(newGot, oldGot) {
				t.Fatalf("orphanedToolOutputs mismatch:\n new: %s\n old: %s", newGot, oldGot)
			}
			gotChanged := !bytes.Equal(newGot, orig)
			if gotChanged != tc.changed {
				t.Fatalf("changed = %v, want %v for %s", gotChanged, tc.changed, tc.body)
			}
		})
	}
}

func TestResponsesGuardLowCostMisses(t *testing.T) {
	run := p04GuardRun.Add(1)
	chatOnly := []byte(keptTurn(fmt.Sprintf("p04-guards-chat-%d", run), "gpt-5.5", codexSocketHistory(128)...))
	scans := countScans(t, chatOnly)
	var sums atomic.Int32
	onHash := func(data []byte) {
		if bytes.Equal(data, chatOnly) {
			sums.Add(1)
		}
	}
	validHashed.Store(&onHash)
	t.Cleanup(func() { validHashed.Store(nil) })

	if hasSealedAgentMessage(chatOnly) {
		t.Fatal("chat-only history reported a sealed agent message")
	}
	if got := orphanedToolOutputs(chatOnly); !bytes.Equal(got, chatOnly) {
		t.Fatal("chat-only history rewritten by orphanedToolOutputs")
	}
	if n := scans.Load(); n != 0 {
		t.Errorf("chat-only misses validated JSON %d times, want 0", n)
	}
	if n := sums.Load(); n != 0 {
		t.Errorf("chat-only misses hashed JSON %d times, want 0", n)
	}
	sealedChatAllocs := testing.AllocsPerRun(5, func() {
		if hasSealedAgentMessage(chatOnly) {
			t.Fatal("unexpected sealed match")
		}
	})
	orphanChatAllocs := testing.AllocsPerRun(5, func() {
		if got := orphanedToolOutputs(chatOnly); len(got) != len(chatOnly) {
			t.Fatal("unexpected rewrite")
		}
	})
	t.Logf("chat_128 (%d B): hasSealedAgentMessage=%.0f allocs, orphanedToolOutputs=%.0f allocs", len(chatOnly), sealedChatAllocs, orphanChatAllocs)
	if sealedChatAllocs > 0 {
		t.Errorf("hasSealedAgentMessage(chat_128) allocated %.0f times, want 0", sealedChatAllocs)
	}
	if orphanChatAllocs > 0 {
		t.Errorf("orphanedToolOutputs(chat_128) allocated %.0f times, want 0", orphanChatAllocs)
	}

	pairedTools := codexSession(60, func(int, map[string]any) {})
	sealedPairedAllocs := testing.AllocsPerRun(5, func() {
		if hasSealedAgentMessage(pairedTools) {
			t.Fatal("unexpected sealed match")
		}
	})
	orphanPairedAllocs := testing.AllocsPerRun(5, func() {
		if got := orphanedToolOutputs(pairedTools); len(got) != len(pairedTools) {
			t.Fatal("unexpected rewrite")
		}
	})
	t.Logf("paired_tools_60 (%d B): hasSealedAgentMessage=%.0f allocs, orphanedToolOutputs=%.0f allocs", len(pairedTools), sealedPairedAllocs, orphanPairedAllocs)
	if sealedPairedAllocs > 0 {
		t.Errorf("hasSealedAgentMessage(paired_tools_60) allocated %.0f times, want 0", sealedPairedAllocs)
	}
	if orphanPairedAllocs > 10 {
		t.Errorf("orphanedToolOutputs(paired_tools_60) allocated %.0f times, want <= 10", orphanPairedAllocs)
	}

	plainAgentWithReasoning := codexSession(60, func(i int, it map[string]any) {
		if i == 0 {
			it["type"] = "agent_message"
		}
		if i == 1 {
			it["encrypted_content"] = "gAAAAA" + strings.Repeat("x", 200)
		}
	})
	sealedPlainAgentAllocs := testing.AllocsPerRun(5, func() {
		if hasSealedAgentMessage(plainAgentWithReasoning) {
			t.Fatal("unexpected sealed match")
		}
	})
	t.Logf("plain_agent_with_reasoning (%d B): hasSealedAgentMessage=%.0f allocs", len(plainAgentWithReasoning), sealedPlainAgentAllocs)
	if sealedPlainAgentAllocs > 10 {
		t.Errorf("hasSealedAgentMessage(plain_agent_with_reasoning) allocated %.0f times, want <= 10", sealedPlainAgentAllocs)
	}
}

func BenchmarkResponsesGuardMisses(b *testing.B) {
	chatOnly := []byte(keptTurn("p04-guards-bench-chat", "gpt-5.5", codexSocketHistory(128)...))
	pairedTools := codexSession(60, func(int, map[string]any) {})
	plainAgentWithReasoning := codexSession(60, func(i int, it map[string]any) {
		if i == 0 {
			it["type"] = "agent_message"
		}
		if i == 1 {
			it["encrypted_content"] = "gAAAAA" + strings.Repeat("x", 200)
		}
	})

	b.Run("hasSealedAgentMessage/chat_128", func(b *testing.B) {
		holdBody(b.Context(), chatOnly)
		b.SetBytes(int64(len(chatOnly)))
		b.ReportAllocs()
		for b.Loop() {
			if hasSealedAgentMessage(chatOnly) {
				b.Fatal("unexpected sealed match")
			}
		}
	})
	b.Run("hasSealedAgentMessage/plain_agent_with_reasoning", func(b *testing.B) {
		holdBody(b.Context(), plainAgentWithReasoning)
		b.SetBytes(int64(len(plainAgentWithReasoning)))
		b.ReportAllocs()
		for b.Loop() {
			if hasSealedAgentMessage(plainAgentWithReasoning) {
				b.Fatal("unexpected sealed match")
			}
		}
	})
	b.Run("orphanedToolOutputs/chat_128", func(b *testing.B) {
		holdBody(b.Context(), chatOnly)
		b.SetBytes(int64(len(chatOnly)))
		b.ReportAllocs()
		for b.Loop() {
			if got := orphanedToolOutputs(chatOnly); len(got) != len(chatOnly) {
				b.Fatal("unexpected rewrite")
			}
		}
	})
	b.Run("orphanedToolOutputs/paired_tools_60", func(b *testing.B) {
		holdBody(b.Context(), pairedTools)
		b.SetBytes(int64(len(pairedTools)))
		b.ReportAllocs()
		for b.Loop() {
			if got := orphanedToolOutputs(pairedTools); len(got) != len(pairedTools) {
				b.Fatal("unexpected rewrite")
			}
		}
	})
}
