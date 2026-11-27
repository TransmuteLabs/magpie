package gateway

import (
	"bytes"
	"strings"
	"testing"
)

func honestSealedTaskBody() []byte {
	return codexSession(60, func(i int, it map[string]any) {
		if i == 419 {
			delete(it, "role")
			delete(it, "id")
			it["type"] = "agent_message"
			it["author"] = "/root"
			it["recipient"] = "/root/worker"
			it["content"] = []any{
				map[string]any{"type": "input_text", "text": "Message Type: NEW_TASK\nPayload:\n"},
				map[string]any{"type": "encrypted_content", "encrypted_content": "gAAAAA" + strings.Repeat("x", 200) + "=="},
			}
		}
	})
}

func realOrphanOutputBody() []byte {
	return codexSession(60, func(i int, it map[string]any) {
		if i == 419 {
			delete(it, "role")
			delete(it, "content")
			it["type"] = "function_call_output"
			it["id"] = "fco_synthetic"
			it["name"] = "send_message_to_thread"
			it["namespace"] = "codex_app"
			it["output"] = "<codex_delegation>synthetic delivery</codex_delegation>"
		}
	})
}

func TestResponsesGuardPositiveRetainedParity(t *testing.T) {
	t.Run("honest_sealed_task", func(t *testing.T) {
		body := honestSealedTaskBody()
		orig := bytes.Clone(body)
		oldGot := wasHasSealedAgentMessage(bytes.Clone(body))
		newGot := hasSealedAgentMessage(body)
		if !bytes.Equal(body, orig) {
			t.Fatal("hasSealedAgentMessage mutated caller buffer")
		}
		if !oldGot || !newGot {
			t.Fatalf("hasSealedAgentMessage = %v, old = %v, want true", newGot, oldGot)
		}
	})
	t.Run("real_orphan_output", func(t *testing.T) {
		body := realOrphanOutputBody()
		orig := bytes.Clone(body)
		oldGot := wasOrphanedToolOutputs(bytes.Clone(body))
		newGot := orphanedToolOutputs(body)
		if !bytes.Equal(body, orig) {
			t.Fatal("orphanedToolOutputs mutated caller buffer")
		}
		if bytes.Equal(newGot, orig) {
			t.Fatal("real orphan tool output was not rewritten")
		}
		if !bytes.Equal(newGot, oldGot) {
			t.Fatal("orphanedToolOutputs diverged from baseline on real orphan output")
		}
		if !bytes.Contains(newGot, []byte("synthetic delivery")) {
			t.Fatal("rewritten orphan output lost delivery text")
		}
	})
}

func BenchmarkResponsesGuardPositiveRetained(b *testing.B) {
	honestSealedTask := honestSealedTaskBody()
	if !hasSealedAgentMessage(honestSealedTask) {
		b.Fatal("honestSealedTaskBody did not match hasSealedAgentMessage")
	}
	realOrphanOutput := realOrphanOutputBody()
	if got := orphanedToolOutputs(realOrphanOutput); bytes.Equal(got, realOrphanOutput) || !bytes.Contains(got, []byte("synthetic delivery")) {
		b.Fatal("realOrphanOutputBody was not rewritten by orphanedToolOutputs")
	}

	b.Run("hasSealedAgentMessage/honest_sealed_task", func(b *testing.B) {
		holdBody(b.Context(), honestSealedTask)
		b.SetBytes(int64(len(honestSealedTask)))
		b.ReportAllocs()
		for b.Loop() {
			if !hasSealedAgentMessage(honestSealedTask) {
				b.Fatal("expected sealed task match")
			}
		}
	})
	b.Run("orphanedToolOutputs/real_orphan_output", func(b *testing.B) {
		holdBody(b.Context(), realOrphanOutput)
		b.SetBytes(int64(len(realOrphanOutput)))
		b.ReportAllocs()
		for b.Loop() {
			got := orphanedToolOutputs(realOrphanOutput)
			if len(got) == 0 || &got[0] == &realOrphanOutput[0] {
				b.Fatal("expected orphan tool output rewrite")
			}
		}
	})
}
