package gateway

import (
	"bytes"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// An output_text part always carries its annotations list, empty or not, as
// OpenAI's own replies do. The AI SDK (@ai-sdk/openai's
// openaiResponsesResponseSchema) requires it on every output_text part of a
// reply asked for whole, and refuses the reply without it as "Invalid JSON
// response"; its stream schema reads no part, so a stream of the same reply
// passed. An upstream relayed as it came (a plugin's Responses API, whose
// stream magpie gathers for a client that asked for one body, plugins#112)
// can leave it out, while what magpie writes itself has it (Winnie7572 on
// X: auto/deepseek-v4.1-flash and glm-5.3-flash through Open Design). A
// relayed message's parts get an empty list where they have none
// (phaseTidy, which goes through every relayed Responses reply's items).

// bareTextPart reports whether a content part, read in place, is an
// output_text with no annotations list.
func bareTextPart(p gjson.Result) bool {
	return p.Get("type").Str == "output_text" && !p.Get("annotations").IsArray()
}

// bareTextItem reports whether an output item, read in place, is a message
// with a part bareTextPart finds.
func bareTextItem(it gjson.Result) bool {
	if it.Get("type").Str != "message" {
		return false
	}
	found := false
	it.Get("content").ForEach(func(_, p gjson.Result) bool {
		found = bareTextPart(p)
		return !found
	})
	return found
}

// anyBareText reports whether a reply's output has an item bareTextItem
// finds.
func anyBareText(output gjson.Result) bool {
	found := false
	output.ForEach(func(_, it gjson.Result) bool {
		found = bareTextItem(it)
		return !found
	})
	return found
}

// annotatePart gives p, an output_text part, an empty annotations list
// where it has none, and reports whether it did.
func annotatePart(p map[string]any) bool {
	if p == nil || p["type"] != "output_text" {
		return false
	}
	if _, ok := p["annotations"].([]any); ok {
		return false
	}
	p["annotations"] = []any{}
	return true
}

// annotateItem gives a message item's output_text parts their annotations
// list, and reports whether it gave any.
func annotateItem(it map[string]any) bool {
	if it == nil || it["type"] != "message" {
		return false
	}
	parts, _ := it["content"].([]any)
	changed := false
	for _, p := range parts {
		if pm, _ := p.(map[string]any); annotatePart(pm) {
			changed = true
		}
	}
	return changed
}

// annotateOutput is annotateItem over a reply's output.
func annotateOutput(output []any) bool {
	changed := false
	for _, it := range output {
		if m, _ := it.(map[string]any); annotateItem(m) {
			changed = true
		}
	}
	return changed
}

type annotationEdit struct {
	start, end  int
	replacement string
}

// annotatedEvent is a Responses stream event's data with the part or item
// it carries given its annotations, and whether it needed them: the
// events that carry a whole part or item, which a client may keep as the
// reply's. response.completed's output is gone through where its phases
// are (phaseTidy.ended).
func annotatedEvent(typ string, data []byte) ([]byte, bool) {
	target, item, bare := bareAnnotationTarget(typ, data)
	if !bare {
		return nil, false
	}
	var inline [4]annotationEdit
	if edits, delta, ok := spliceAnnotationEdits(data, target, item, inline[:0]); ok {
		return applyAnnotationEdits(data, edits, delta), true
	}
	return annotatedEventLegacy(data)
}

// annotateSSEEvent applies annotatedEvent directly to an SSE event frame.
// When direct is true, data is ev[dataStart : dataStart+len(data)] on a
// single "data: " line, so byte-local edits build the new event frame in
// one allocation instead of allocating data and rewriting ev via withData.
func annotateSSEEvent(ev []byte, typ string, data []byte, dataStart int, direct bool) ([]byte, []byte, bool) {
	target, item, bare := bareAnnotationTarget(typ, data)
	if !bare {
		return nil, nil, false
	}
	var inline [4]annotationEdit
	if edits, delta, ok := spliceAnnotationEdits(data, target, item, inline[:0]); ok {
		if direct {
			out := make([]byte, 0, len(ev)+delta)
			out = append(out, ev[:dataStart]...)
			out = appendAnnotationEdits(out, data, edits)
			out = append(out, ev[dataStart+len(data):]...)
			newEnd := dataStart + len(data) + delta
			return out, out[dataStart:newEnd:newEnd], true
		}
		nb := applyAnnotationEdits(data, edits, delta)
		return withData(ev, nb), nb, true
	}
	nb, ok := annotatedEventLegacy(data)
	if !ok {
		return nil, nil, false
	}
	return withData(ev, nb), nb, true
}

func bareAnnotationTarget(typ string, data []byte) (gjson.Result, bool, bool) {
	switch typ {
	case "response.output_item.added", "response.output_item.done":
		target := getIn(data, "item")
		return target, true, bareTextItem(target)
	case "response.content_part.added", "response.content_part.done":
		target := getIn(data, "part")
		return target, false, bareTextPart(target)
	default:
		return gjson.Result{}, false, false
	}
}

func annotatedEventLegacy(data []byte) ([]byte, bool) {
	var e map[string]any
	if decodeNumbers(data, &e) != nil {
		return nil, false
	}
	it, _ := e["item"].(map[string]any)
	part, _ := e["part"].(map[string]any)
	if !annotateItem(it) && !annotatePart(part) {
		return nil, false
	}
	nb, err := marshalPlain(e)
	return nb, err == nil
}

func applyAnnotationEdits(data []byte, edits []annotationEdit, delta int) []byte {
	out := make([]byte, 0, len(data)+delta)
	return appendAnnotationEdits(out, data, edits)
}

func appendAnnotationEdits(out, data []byte, edits []annotationEdit) []byte {
	last := 0
	for _, change := range edits {
		out = append(out, data[last:change.start]...)
		out = append(out, change.replacement...)
		last = change.end
	}
	return append(out, data[last:]...)
}

func spliceAnnotationEdits(data []byte, target gjson.Result, item bool, edits []annotationEdit) ([]annotationEdit, int, bool) {
	if bytes.IndexAny(data, "\r\n") >= 0 || bodyHas(data, `\u`) || !utf8.Valid(data) || !jsonCheck(data) {
		return nil, 0, false
	}
	other := `"item"`
	if item {
		other = `"part"`
	}
	if !uniqueAnnotationObject(trimJSON(data), other) {
		return nil, 0, false
	}
	delta := 0
	visit := func(part gjson.Result) bool {
		if !part.IsObject() {
			return true
		}
		end := part.Index + len(part.Raw)
		if part.Index <= 0 || end > len(data) || !uniqueAnnotationObject(data[part.Index:end], "") {
			return false
		}
		if part.Get("type").Str != "output_text" {
			return true
		}
		ann := part.Get("annotations")
		if ann.IsArray() {
			return true
		}
		change := annotationEdit{part.Index + 1, part.Index + 1, `"annotations":[],`}
		if ann.Exists() {
			change = annotationEdit{ann.Index, ann.Index + len(ann.Raw), "[]"}
			if change.start <= part.Index || change.end >= end {
				return false
			}
		}
		delta += len(change.replacement) - (change.end - change.start)
		edits = append(edits, change)
		return true
	}
	if item {
		end := target.Index + len(target.Raw)
		if !target.IsObject() || target.Index <= 0 || end > len(data) || !uniqueAnnotationObject(data[target.Index:end], "") {
			return nil, 0, false
		}
		content := target.Get("content")
		if !content.IsArray() {
			return nil, 0, false
		}
		ok := true
		content.ForEach(func(_, part gjson.Result) bool {
			ok = visit(part)
			return ok
		})
		if !ok {
			return nil, 0, false
		}
	} else if !visit(target) {
		return nil, 0, false
	}
	if len(edits) == 0 {
		return nil, 0, false
	}
	return edits, delta, true
}

func uniqueAnnotationObject(data []byte, forbid string) bool {
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	var inline [8]string
	seen := inline[:0]
	var overflow map[string]struct{}
	unique := true
	eachMember(data, func(key, _ []byte) bool {
		name := bytesStr(key)
		if forbid != "" && name == forbid {
			unique = false
			return false
		}
		if overflow != nil {
			if _, repeated := overflow[name]; repeated {
				unique = false
				return false
			}
			overflow[name] = struct{}{}
			return true
		}
		for _, prev := range seen {
			if prev == name {
				unique = false
				return false
			}
		}
		if len(seen) < len(inline) {
			seen = append(seen, name)
			return true
		}
		overflow = make(map[string]struct{}, len(seen)+1)
		for _, prev := range seen {
			overflow[prev] = struct{}{}
		}
		overflow[name] = struct{}{}
		return true
	})
	return unique
}
