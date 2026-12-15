package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// anyUnphased, read in place, finds the items unphased finds in a decoded
// reply, so a reply it lets through as it came is one phaseOutput would
// have left alone.
func TestAnyUnphasedAgreesWithUnphased(t *testing.T) {
	items := []string{
		`{"type":"message","role":"assistant","phase":"commentary"}`,
		`{"type":"message","role":"assistant"}`,
		`{"type":"message"}`,
		`{"type":"message","role":"user"}`,
		`{"type":"message","role":null}`,
		`{"type":"message","role":"assistant","phase":""}`,
		`{"type":"message","role":"assistant","phase":null}`,
		`{"type":"message","role":"assistant","phase":1}`,
		`{"type":"reasoning"}`,
		`{"type":"function_call","name":"shell"}`,
		`{"type":["message"]}`,
		`"message"`,
	}
	for _, it := range items {
		var m map[string]any
		_ = json.Unmarshal([]byte(it), &m)
		want := unphased(m)
		if got := anyUnphased(gjson.Parse("[" + it + "]")); got != want {
			t.Errorf("%s: anyUnphased %v, unphased %v", it, got, want)
		}
		two := `[{"type":"message","role":"assistant","phase":"final_answer"},` + it + `]`
		if got := anyUnphased(gjson.Parse(two)); got != want {
			t.Errorf("after a phased message, %s: anyUnphased %v, unphased %v", it, got, want)
		}
	}
	if anyUnphased(gjson.Parse(`{"type":"message"}`)) {
		t.Error("an output that isn't a list has nothing to phase")
	}
}

func TestEventDataJoinsAsSSE(t *testing.T) {
	for ev, want := range map[string]string{
		"event: x\ndata: {\"a\":1}\n\n":    `{"a":1}`,
		"data:{\"a\":1}\r\n\r\n":           `{"a":1}`,
		"data: a\ndata:  b\ndata: c\n\n":   "a\n b\nc",
		": ping\n\n":                       "",
		"id: 1\ndata: one\r\nretry: 5\n\n": "one",
	} {
		if got := string(eventData([]byte(ev))); got != want {
			t.Errorf("%q: %q, want %q", ev, got, want)
		}
	}
}

// A stream split anywhere comes out of both tidies as it went in when
// nothing in it needs tidying, however its writes fall.
func TestTidiesPassAStreamSplitAnywhere(t *testing.T) {
	stream := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\"}}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"item_id\":\"m1\",\"delta\":\"hi\"}\r\n\r\n" +
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"final_answer\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"output\":[{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"phase\":\"final_answer\"}]}}\n\n"
	for _, step := range []int{1, 7, 64, len(stream)} {
		ids, phases := &idTidy{}, &phaseTidy{sse: true}
		var got []byte
		for i := 0; i < len(stream); i += step {
			b := []byte(stream[i:min(i+step, len(stream))])
			got = append(got, phases.write(ids.write(b))...)
			clear(b) // the caller's buffer is read again for its next write
		}
		got = append(got, phases.write(ids.flush())...)
		got = append(got, phases.flush()...)
		if !bytes.Equal(got, []byte(stream)) {
			t.Fatalf("written %d bytes at a time:\n%s\nwant\n%s", step, got, stream)
		}
	}
}

func TestRelayedCommentEventsDoNotAllocate(t *testing.T) {
	chunk := []byte(strings.Repeat(": keepalive\r\n\r\n", 128))
	ids, phases := &idTidy{}, &phaseTidy{sse: true}
	allocs := testing.AllocsPerRun(20, func() {
		if got := phases.write(ids.write(chunk)); !bytes.Equal(got, chunk) {
			t.Fatalf("comment events changed: %q", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("comment events allocated %.0f times", allocs)
	}
}

func TestPhaseTidyWriteSingleRewrittenEventAllocations(t *testing.T) {
	const size = 512 << 10
	text := strings.Repeat("x", size)
	for _, tc := range []struct {
		name   string
		ending string
	}{
		{"lf", "\n"},
		{"crlf", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := []byte("event: response.output_item.done" + tc.ending +
				"data: " + `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"` + text + `"}]}}` +
				tc.ending + tc.ending)
			want := []byte("event: response.output_item.done" + tc.ending +
				"data: " + `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"annotations":[],"type":"output_text","text":"` + text + `"}]}}` +
				tc.ending + tc.ending)
			original := bytes.Clone(event)
			p := &phaseTidy{sse: true}
			got := p.write(event)
			if !bytes.Equal(got, want) {
				t.Fatalf("output len=%d, want %d", len(got), len(want))
			}
			if !bytes.Equal(event, original) {
				t.Fatal("input event mutated")
			}
			if len(p.buf.b[p.buf.gone:]) != 0 {
				t.Fatalf("unexpected pending rest len=%d", len(p.buf.b[p.buf.gone:]))
			}
			// Stock e4ddae173 allocates ~2.2 MiB/op here across spliceAnnotations,
			// withData, and tidyEvents' make+growslice. One pre-sized event buffer
			// keeps total bytes per op well under 1.5x the event length.
			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				state := &phaseTidy{sse: true}
				for b.Loop() {
					if out := state.write(event); len(out) != len(want) {
						b.Fatalf("len=%d, want %d", len(out), len(want))
					}
				}
			})
			gotBytes := res.AllocedBytesPerOp()
			wantMax := int64(len(event) + len(event)/2)
			if gotBytes > wantMax {
				t.Fatalf("phaseTidy.write allocated %d B/op (allocs=%d), want <= %d B/op", gotBytes, res.AllocsPerOp(), wantMax)
			}
		})
	}
}

func TestTidyEventsSplitBoundariesAndRewrites(t *testing.T) {
	feed := func(rest, chunk []byte, event func([]byte) []byte) ([]byte, []byte) {
		buf := stageBuf{b: rest}
		buf.add(chunk)
		out := tidyEvents(&buf, event)
		return out, buf.b[buf.gone:]
	}
	t.Run("split separators across pending tail", func(t *testing.T) {
		for _, ev := range []string{
			"event: x\ndata: 0123456789\n\n",
			"event: x\ndata: 0123456789\n\r\n",
			"event: x\r\ndata: 0123456789\r\n\r\n",
		} {
			for split := 1; split < len(ev); split++ {
				seen := 0
				id := func(b []byte) []byte {
					seen++
					return b
				}
				out1, rest1 := feed(nil, []byte(ev[:split]), id)
				out2, rest2 := feed(rest1, []byte(ev[split:]), id)
				combined := append(append([]byte(nil), out1...), out2...)
				if seen != 1 || string(combined) != ev || len(rest2) != 0 {
					t.Fatalf("ev=%q split=%d: seen=%d got=%q rest=%q", ev, split, seen, combined, rest2)
				}
			}
		}
	})

	t.Run("multi-event unchanged plus growing rewrite plus partial tail", func(t *testing.T) {
		ev1 := "data: first\n\n"
		ev2 := "data: second\n\n"
		tail := "data: half"
		chunk := []byte(ev1 + ev2 + tail)
		out, rest := feed(nil, chunk, func(ev []byte) []byte {
			if bytes.Contains(ev, []byte("second")) {
				return []byte("data: second-grown-by-seventeen-bytes\n\n")
			}
			return ev
		})
		want := ev1 + "data: second-grown-by-seventeen-bytes\n\n"
		if string(out) != want || string(rest) != tail {
			t.Fatalf("out=%q rest=%q, want %q / %q", out, rest, want, tail)
		}
	})

	t.Run("dropped events followed by kept or dropped", func(t *testing.T) {
		ev1 := "data: drop1\n\n"
		ev2 := "data: keep2\n\n"
		out, rest := feed(nil, []byte(ev1+ev2), func(ev []byte) []byte {
			if bytes.Contains(ev, []byte("drop1")) {
				return nil
			}
			return ev
		})
		if string(out) != ev2 || len(rest) != 0 {
			t.Fatalf("out=%q rest=%q, want %q / empty", out, rest, ev2)
		}
		out, rest = feed(nil, []byte(ev1+ev1), func([]byte) []byte { return nil })
		if len(out) != 0 || len(rest) != 0 {
			t.Fatalf("expected empty output and rest, got out=%q rest=%q", out, rest)
		}
	})
}

func TestWithDataParity(t *testing.T) {
	for _, tc := range []struct {
		name, ev, data, want string
	}{
		{"lf", "event: x\ndata: old\n\n", "new", "event: x\ndata: new\n\n"},
		{"crlf", "event: x\r\ndata: old\r\n\r\n", "new", "event: x\r\ndata: new\r\n\r\n"},
		{"no-space", "data:old\n\n", "new", "data: new\n\n"},
		{"multiline-data", "event: x\ndata: one\ndata: two\nid: 7\n\n", "merged", "event: x\ndata: merged\nid: 7\n\n"},
		{"double-cr", "data: old\r\r\n\n", "new", "data: new\r\r\n\n"},
		{"no-data-line", ": ping\n\n", "ignored", ": ping\n\n"},
		{"no-trailing-nl", "data: old", "new", "data: new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(withData([]byte(tc.ev), []byte(tc.data))); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPhaseTidyWriteDirectAndFallbackParity(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{
			"direct-single-data-space",
			"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"hi"}]}}` + "\n\n",
			"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"annotations":[],"type":"output_text","text":"hi"}]}}` + "\n\n",
		},
		{
			"no-space-data-normalized",
			"data:" + `{"type":"response.content_part.done","part":{"type":"output_text","text":"hi"}}` + "\n\n",
			"data: " + `{"type":"response.content_part.done","part":{"annotations":[],"type":"output_text","text":"hi"}}` + "\n\n",
		},
		{
			"multiline-data-fallback",
			"data: " + `{"type":"response.content_part.done",` + "\ndata: " + `"part":{"type":"output_text","text":"hi"}}` + "\n\n",
			"data: " + `{"part":{"annotations":[],"text":"hi","type":"output_text"},"type":"response.content_part.done"}` + "\n\n",
		},
		{
			"unicode-escape-legacy-fallback",
			"data: " + `{"type":"response.content_part.done","part":{"type":"output_text","text":"\ud800"}}` + "\n\n",
			"data: " + `{"part":{"annotations":[],"text":"�","type":"output_text"},"type":"response.content_part.done"}` + "\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, step := range []int{7, 64, len(tc.in)} {
				ids, phases := &idTidy{}, &phaseTidy{sse: true}
				var got []byte
				for i := 0; i < len(tc.in); i += step {
					b := []byte(tc.in[i:min(i+step, len(tc.in))])
					got = append(got, phases.write(ids.write(b))...)
					clear(b)
				}
				got = append(got, phases.write(ids.flush())...)
				got = append(got, phases.flush()...)
				if string(got) != tc.want {
					t.Fatalf("step=%d:\ngot  %q\nwant %q", step, got, tc.want)
				}
			}
		})
	}
}

func BenchmarkPhaseTidyWriteLongAnnotation(b *testing.B) {
	for _, size := range []int{1024, 512 << 10} {
		event := []byte("event: response.output_item.done\r\ndata: " + `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"` + strings.Repeat("x", size) + `"}]}}` + "\r\n\r\n")
		wantLen := len(event) + len(`,"annotations":[]`)
		b.Run(fmt.Sprintf("whole-%d", size), func(b *testing.B) {
			state := phaseTidy{sse: true}
			b.ReportAllocs()
			b.SetBytes(int64(len(event)))
			for b.Loop() {
				if out := state.write(event); len(out) != wantLen {
					b.Fatalf("len=%d, want %d", len(out), wantLen)
				}
			}
		})
		b.Run(fmt.Sprintf("chunk32k-%d", size), func(b *testing.B) {
			ids, phases := &idTidy{}, &phaseTidy{sse: true}
			b.ReportAllocs()
			b.SetBytes(int64(len(event)))
			const chunkSize = 32 << 10
			for b.Loop() {
				total := 0
				for off := 0; off < len(event); off += chunkSize {
					end := min(off+chunkSize, len(event))
					total += len(phases.write(ids.write(event[off:end])))
				}
				if total != wantLen {
					b.Fatalf("len=%d, want %d", total, wantLen)
				}
			}
		})
	}
}
