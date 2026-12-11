package gateway

import (
	"bytes"
	"encoding/json"

	"github.com/tidwall/gjson"
)

// An assistant message in a Responses reply says its phase, as OpenAI's
// own models' do: "commentary" for what the model said on the way (before
// a call), "final_answer" for the answer that ends the turn. Codex folds a
// finished turn's commentary and calls under "Worked for …" and leaves the
// final answer out, and reads a message with no phase as an answer, so a
// model magpie translates had every progress line left unfolded (#2437).
//
// A message's phase is known only from what comes after it: a call, a
// search or another message makes it commentary; the reply ending with
// nothing but reasoning after it makes it the final answer. A reply cut
// short (incomplete, failed, cut mid-stream) guesses no final answer, and
// a phase the upstream wrote is kept.

const (
	phaseCommentary = "commentary"
	phaseFinal      = "final_answer"
)

// heldMost is how many events may wait behind a message whose phase isn't
// known yet; past it they go on, and the message without a phase.
const heldMost = 512

// unphased reports whether an output item is an assistant message with no
// phase of its own.
func unphased(it map[string]any) bool {
	if it == nil || it["type"] != "message" {
		return false
	}
	if r, ok := it["role"]; ok && r != "assistant" {
		return false
	}
	p, _ := it["phase"].(string)
	return p == ""
}

// anyUnphased reports whether a reply's output has an item unphased
// would give a phase, read in place: a reply whose messages all have one
// (OpenAI's own) goes as it came without being decoded whole.
func anyUnphased(output gjson.Result) bool {
	if !output.IsArray() {
		return false
	}
	found := false
	output.ForEach(func(_, it gjson.Result) bool {
		typ, role, phase := it.Get("type"), it.Get("role"), it.Get("phase")
		if typ.Type != gjson.String || typ.Str != "message" {
			return true
		}
		if role.Exists() && (role.Type != gjson.String || role.Str != "assistant") {
			return true
		}
		found = phase.Type != gjson.String || phase.Str == ""
		return !found
	})
	return found
}

// phaseOutput gives each assistant message in a reply's output its phase,
// and reports whether it gave any. done is whether the reply ended
// completed: only then is the last message the final answer.
func phaseOutput(output []any, done bool) bool {
	last := -1 // the last item that isn't reasoning
	for i, it := range output {
		if m, _ := it.(map[string]any); m != nil && m["type"] != "reasoning" {
			last = i
		}
	}
	changed := false
	for i, it := range output {
		m, _ := it.(map[string]any)
		if !unphased(m) {
			continue
		}
		switch {
		case i < last:
			m["phase"] = phaseCommentary
		case i == last && done:
			m["phase"] = phaseFinal
		default:
			continue
		}
		changed = true
	}
	return changed
}

// phaseTidy gives, in a relayed Responses reply, its assistant messages a
// phase where the upstream wrote none, and their output_text parts the
// annotations list an upstream left out (output_text_shape.go). In a stream a message's
// output_item.done waits, with what comes after it, until the next item
// that isn't reasoning (commentary) or the reply's end (final answer); a
// reply that isn't a stream is held whole and gone through at the end.
// An item can be added before the message before it is done (Grok adds a
// call while its message still streams, and ends the call first), so a
// message is commentary at once when an item after it was added already.
type phaseTidy struct {
	sse  bool
	buf  []byte   // a stream's part of an event, or a whole reply
	held [][]byte // events waiting on the first's message's phase
	// heldAt is where the held message is in the reply
	heldAt place
	// added is every item added so far that isn't reasoning, in order
	added []place
}

// place is where an output item is in a reply: its output_index (-1
// when its event gave none) and its id.
type place struct {
	index int64
	id    string
}

func placeOf(data []byte) place {
	at := place{index: -1, id: topGet(data, "item").Get("id").String()}
	if i := topGet(data, "output_index"); i.Type == gjson.Number {
		at.index = i.Int()
	}
	return at
}

// before reports whether the item at a comes before the item at b in the
// reply: by output_index where both have one, else by which was added
// first. ok is false when neither says.
func (t *phaseTidy) before(a, b place) (yes, ok bool) {
	if a.index >= 0 && b.index >= 0 {
		return a.index < b.index, true
	}
	ai, bi := -1, -1
	for i, at := range t.added {
		if a.id != "" && at.id == a.id && ai < 0 {
			ai = i
		}
		if b.id != "" && at.id == b.id && bi < 0 {
			bi = i
		}
	}
	if ai < 0 || bi < 0 {
		return false, false
	}
	return ai < bi, true
}

// addedAfter reports whether an item that isn't reasoning, after the
// message at msg in the reply, was added already: the message is then
// commentary, whatever comes after its done.
func (t *phaseTidy) addedAfter(msg place) bool {
	for _, at := range t.added {
		if msg.id != "" && at.id == msg.id {
			continue
		}
		if yes, ok := t.before(msg, at); ok && yes {
			return true
		}
	}
	return false
}

func (t *phaseTidy) write(b []byte) []byte {
	if !t.sse {
		t.buf = append(t.buf, b...)
		return nil
	}
	out, rest := tidyEvents(t.buf, b, t.event)
	t.buf = rest
	return out
}

// tidyEvents runs each whole event through event. The unchanged output can
// borrow chunk until the caller writes it. pending is the unfinished tail
// from a prior call (containing no event boundary); callbacks that hold whole
// events likewise take a copy.
func tidyEvents(pending, chunk []byte, event func(ev []byte) []byte) (out, rest []byte) {
	buf := chunk
	scan := 0
	if len(pending) > 0 {
		if len(pending) > 2 {
			scan = len(pending) - 2
		}
		buf = append(pending, chunk...)
	}
	at := 0
	rewritten := false
	for {
		n := eventEnd(buf[at+scan:])
		if n < 0 {
			break
		}
		n += scan
		scan = 0
		ev := buf[at : at+n : at+n]
		replacement := event(ev)
		if rewritten {
			if len(replacement) > 0 {
				if out == nil {
					if at+n == len(buf) {
						out = replacement[:len(replacement):len(replacement)]
					} else {
						out = make([]byte, 0, len(buf)-at-n+len(replacement))
						out = append(out, replacement...)
					}
				} else {
					out = append(out, replacement...)
				}
			}
		} else if len(replacement) != n || &replacement[0] != &ev[0] {
			rewritten = true
			if at == 0 && at+n == len(buf) {
				if len(replacement) > 0 {
					out = replacement[:len(replacement):len(replacement)]
				}
			} else if at > 0 || len(replacement) > 0 {
				out = make([]byte, 0, len(buf)-n+len(replacement))
				out = append(out, buf[:at]...)
				out = append(out, replacement...)
			}
		}
		at += n
	}
	if at == 0 {
		if len(pending) > 0 {
			return nil, buf
		}
		return nil, append(pending[:0], buf...)
	}
	if !rewritten {
		out = buf[:at:at]
	}
	if at == len(buf) {
		return out, nil
	}
	return out, bytes.Clone(buf[at:])
}

func (t *phaseTidy) flush() []byte {
	b := t.buf
	t.buf = nil
	if !t.sse {
		if out, ok := phaseWhole(b); ok {
			return out
		}
		return b
	}
	// a stream that ended with a message still waiting: nothing says it
	// ended the turn, so it goes as it came
	out := t.release("")
	return append(out, b...)
}

// eventData is an event's data, joined as SSE joins it. An event of one
// data line, as nearly every upstream's is, gets ev's own bytes, so what
// it gives is only read.
func eventData(ev []byte) []byte {
	data, _, _ := eventDataSpan(ev)
	return data
}

// eventDataSpan is eventData together with the byte offset of data inside ev
// when ev has a single "data: " line whose payload is returned in place.
func eventDataSpan(ev []byte) (data []byte, start int, direct bool) {
	var first []byte
	n := 0
	offset := 0
	for rest := ev; len(rest) > 0; {
		line, tail, found := bytes.Cut(rest, []byte("\n"))
		lineLen := len(line)
		if found {
			lineLen++
		}
		d, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
		if ok {
			hasSpace := len(d) > 0 && d[0] == ' '
			if hasSpace {
				d = d[1:]
			}
			switch n {
			case 0:
				first = d
				if hasSpace {
					start = offset + len("data: ")
					direct = true
				}
			case 1:
				direct = false
				data = append(append(append([]byte(nil), first...), '\n'), d...)
			default:
				data = append(append(data, '\n'), d...)
			}
			n++
		}
		offset += lineLen
		rest = tail
	}
	if n == 1 {
		return first, start, direct
	}
	return data, 0, false
}

// withData is ev with its data lines put back as data.
func withData(ev, data []byte) []byte {
	size := 0
	put := false
	for rest := ev; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i+1], rest[i+1:]
		} else {
			rest = nil
		}
		body := bytes.TrimRight(line, "\r\n")
		if bytes.HasPrefix(body, []byte("data:")) {
			if !put {
				size += len("data: ") + len(data) + len(line) - len(body)
				put = true
			}
			continue
		}
		size += len(line)
	}
	out := make([]byte, 0, size)
	put = false
	for rest := ev; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i+1], rest[i+1:]
		} else {
			rest = nil
		}
		body := bytes.TrimRight(line, "\r\n")
		if bytes.HasPrefix(body, []byte("data:")) {
			if !put {
				out = append(append(append(out, "data: "...), data...), line[len(body):]...)
				put = true
			}
			continue
		}
		out = append(out, line...)
	}
	return out
}

func (t *phaseTidy) event(ev []byte) []byte {
	data, dataStart, direct := eventDataSpan(ev)
	typ := getIn(data, "type").Str
	if ne, nb, ok := annotateSSEEvent(ev, typ, data, dataStart, direct); ok {
		ev, data = ne, nb
	}
	if t.held != nil {
		switch typ {
		case "response.output_item.added":
			if getIn(data, "item.type").Str == "reasoning" {
				return t.hold(ev)
			}
			return append(t.release(phaseCommentary), t.event(ev)...)
		case "response.output_item.done":
			if !unphasedDone(data) {
				break
			}
			// another message, added before the held one was done
			at := placeOf(data)
			if yes, ok := t.before(t.heldAt, at); ok && yes {
				return append(t.release(phaseCommentary), t.event(ev)...)
			}
			if yes, ok := t.before(at, t.heldAt); ok && yes {
				if nb, ok := phasedEvent(data, phaseCommentary); ok {
					ev = withData(ev, nb)
				}
			}
		case "response.completed":
			return append(t.release(phaseFinal), t.ended(ev, data, true)...)
		case "response.incomplete", "response.failed", "error":
			return append(t.release(""), t.ended(ev, data, false)...)
		}
		return t.hold(ev)
	}
	switch typ {
	case "response.output_item.added":
		if topGet(data, "item").Get("type").String() != "reasoning" {
			t.added = append(t.added, placeOf(data))
		}
	case "response.output_item.done":
		if unphasedDone(data) {
			at := placeOf(data)
			if t.addedAfter(at) {
				if nb, ok := phasedEvent(data, phaseCommentary); ok {
					return withData(ev, nb)
				}
				return ev
			}
			t.held, t.heldAt = [][]byte{append([]byte(nil), ev...)}, at
			return nil
		}
	case "response.completed":
		return t.ended(ev, data, true)
	case "response.incomplete":
		return t.ended(ev, data, false)
	}
	return ev
}

// unphasedDone reports whether an output_item.done event's item is a
// message with no phase of its own.
func unphasedDone(data []byte) bool {
	it := topGet(data, "item")
	return it.Get("type").String() == "message" && it.Get("role").String() != "user" && it.Get("phase").String() == ""
}

func (t *phaseTidy) hold(ev []byte) []byte {
	t.held = append(t.held, append([]byte(nil), ev...))
	if len(t.held) > heldMost {
		return t.release("")
	}
	return nil
}

// release is the waiting events, the message among them given phase (or
// left as it came, for "").
func (t *phaseTidy) release(phase string) []byte {
	held := t.held
	t.held = nil
	if len(held) == 0 {
		return nil
	}
	if phase != "" {
		if nb, ok := phasedEvent(eventData(held[0]), phase); ok {
			held[0] = withData(held[0], nb)
		}
	}
	return bytes.Join(held, nil)
}

// ended is the reply's last event, its output's messages given their phase
// as the stream gave them.
func (t *phaseTidy) ended(ev, data []byte, done bool) []byte {
	if output := getIn(data, "response.output"); !anyUnphased(output) && !anyBareText(output) {
		return ev
	}
	var e map[string]any
	if decodeNumbers(data, &e) != nil {
		return ev
	}
	res, _ := e["response"].(map[string]any)
	out, _ := res["output"].([]any)
	phased := phaseOutput(out, done)
	if !annotateOutput(out) && !phased {
		return ev
	}
	nb, err := marshalPlain(e)
	if err != nil {
		return ev
	}
	return withData(ev, nb)
}

// phasedEvent is an output_item.done event with its message given phase.
func phasedEvent(data []byte, phase string) ([]byte, bool) {
	var e map[string]any
	if decodeNumbers(data, &e) != nil {
		return nil, false
	}
	it, _ := e["item"].(map[string]any)
	if !unphased(it) {
		return nil, false
	}
	it["phase"] = phase
	nb, err := marshalPlain(e)
	return nb, err == nil
}

// phaseWhole is a whole Responses reply with its messages' phases and
// their parts' annotations.
func phaseWhole(b []byte) ([]byte, bool) {
	var res map[string]any
	if decodeNumbers(b, &res) != nil || res == nil || res["object"] != "response" {
		return nil, false
	}
	out, _ := res["output"].([]any)
	phased := phaseOutput(out, res["status"] == "completed")
	if !annotateOutput(out) && !phased {
		return nil, false
	}
	nb, err := marshalPlain(res)
	return nb, err == nil
}

func decodeNumbers(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(v)
}
