package gateway

// The text behind the context window card (masaka on Discord): click a
// part of the prompt, and see what the request sent there — the agent's
// system prompt, each tool's definition, an instruction file, a turn.
//
// The routing history keeps a prompt's sizes and names only. The text is
// read again from the request's body, which the trace holds for the last
// few requests: in memory only, never written to disk or sent anywhere,
// and masked (redacted), the same body the Recent calls keep: the
// request as the agent sent it, before a try's own changes for its
// provider (a model's system prompt, a translation, a plugin's fetch).
// When magpie quits, or a request is older than the last promptBodies,
// its text is gone.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

const (
	// promptBodies is how many requests' bodies the trace keeps for
	// their text
	promptBodies = 10
	// promptBodyMax is the largest body kept; a larger one's text isn't
	promptBodyMax = 32 << 20
	// promptBodiesMax is what the kept bodies take at most together, the
	// oldest going first
	promptBodiesMax = 64 << 20
)

// keptBody is a request's body, kept for its prompt's text.
type keptBody struct {
	id   int64
	from provider.Protocol
	// body is the whole body, as keptBodyOf gives it. The trace keeps it
	// as segs, its pieces in order, of n bytes together: the first ones
	// shared with a body kept before it (sharedSegs)
	body []byte
	plan *keptTurnPlan
	segs [][]byte
	n    int
	// plain: body went unmasked, and is masked when its text is read
	plain bool
	// images are the kept pictures body names, held while it is kept
	// (leanImages)
	images []int64
}

func (b keptBody) retainedCap() int {
	if b.plan != nil {
		return b.plan.logicalLen
	}
	if len(b.segs) > 1 {
		return b.n
	}
	return cap(b.body)
}

func (t *trace) keepPromptBodyPlan(policy settings.RequestTextPolicy, id int64, from provider.Protocol, plan *socketTurnPlan, plain bool) {
	if policy.Hidden || plan == nil || plan.logicalLen == 0 {
		return
	}
	if plan.logicalLen > promptBodyMax {
		if !plan.hasDataImage {
			return
		}
		t.keepPromptBody(policy, id, from, plan.materialize(), plain, false)
		return
	}
	snap := plan.promptSnapshot()
	policy.Use(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.bodies = append(t.bodies, keptBody{id: id, from: from, plan: snap, plain: plain})
		t.trimPromptBodies()
	})
}

// keepPromptBody keeps a request's masked body for its prompt's text, dropping
// the oldest past promptBodies or promptBodiesMax.
func (t *trace) keepPromptBody(policy settings.RequestTextPolicy, id int64, from provider.Protocol, body []byte, plain, socketBody bool) {
	if policy.Hidden {
		return
	}
	// its pictures kept apart, so a conversation of pictures keeps its
	// text (leanImages)
	lean, images := leanImages(body, true)
	kept := retainedPromptBody(lean)
	if kept == nil {
		letGoImages(images)
		return
	}
	if socketBody && &kept[0] == &body[0] {
		// The card can outlive the socket. It owns a separate copy of the
		// text whenever image stripping or capacity trimming didn't copy it.
		kept = append(make([]byte, 0, len(kept)), kept...)
	}
	t.mu.Lock()
	previous := make([][][]byte, len(t.bodies))
	for i, b := range t.bodies {
		previous[i] = b.segs
	}
	t.mu.Unlock()
	segs := sharedSegs(kept, previous)
	n := len(kept)
	if len(segs) == 1 {
		kept = segs[0]
	} else {
		kept = nil
	}
	if !policy.Use(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.bodies = append(t.bodies, keptBody{id: id, from: from, body: kept, segs: segs, n: n, plain: plain, images: images})
		t.trimPromptBodies()
	}) {
		letGoImages(images)
	}
}

func retainedPromptBody(body []byte) []byte {
	if len(body) == 0 || len(body) > promptBodyMax {
		return nil
	}
	if cap(body) > promptBodyMax || cap(body) > 2*len(body) {
		compact := make([]byte, len(body))
		copy(compact, body)
		return compact
	}
	return body
}

func (t *trace) trimPromptBodies() {
	total := 0
	for _, b := range t.bodies {
		total += b.retainedCap()
	}
	for len(t.bodies) > promptBodies || total > promptBodiesMax {
		total -= t.bodies[0].retainedCap()
		letGoImages(t.bodies[0].images)
		t.bodies[0] = keptBody{}
		t.bodies = t.bodies[1:]
	}
}

// maskedBody puts body, masked, in place of route id's plain kept body.
func (t *trace) maskedBody(id int64, body []byte, images []int64) {
	body = retainedPromptBody(body)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.bodies {
		if t.bodies[i].id == id && t.bodies[i].plain {
			if body == nil {
				letGoImages(t.bodies[i].images)
				t.bodies = slices.Delete(t.bodies, i, i+1)
				return
			}
			holdImages(images)
			letGoImages(t.bodies[i].images)
			t.bodies[i].segs, t.bodies[i].n = [][]byte{body}, len(body)
			t.bodies[i].body, t.bodies[i].plan, t.bodies[i].plain, t.bodies[i].images = body, nil, false, images
			t.trimPromptBodies()
			return
		}
	}
}

// keptBodyOf is a route's kept body, its pictures held for the reader
// until done is called, should the body go meanwhile; false when it isn't
// kept.
func (t *trace) keptBodyOf(id int64) (kb keptBody, done func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range t.bodies {
		if b.id == id {
			holdImages(b.images)
			b.body = b.whole()
			return b, func() { letGoImages(b.images) }, true
		}
	}
	return keptBody{}, func() {}, false
}

// whole is b's body in one piece: its own, kept whole, or its pieces
// joined in a copy of its own.
func (b keptBody) whole() []byte {
	if len(b.segs) == 0 {
		return b.body
	}
	if len(b.segs) == 1 {
		return b.segs[0]
	}
	out := make([]byte, 0, b.n)
	for _, s := range b.segs {
		out = append(out, s...)
	}
	return out
}

const (
	// shareMin is the least a body shares with one kept before it for
	// the two to share it; a smaller body is kept whole
	shareMin = 32 << 10
	// shareSegs is the most pieces a body is kept in: one that would take
	// more is kept whole, and the bodies after it share its pieces
	shareSegs = 32
)

// sharedSegs is how body is kept beside the bodies kept before it, each
// given by its pieces: the part at its start that one of them has too
// (the most of any), as that one's pieces, and the rest in a copy of its
// own. A conversation's next request is the last one with a turn or two
// more, so ten of a long conversation kept ten copies of its history
// (a request of 2 MB took 20 MB): each now keeps only what it added. Kept
// whole when none shares at least shareMin and half of it, and half of
// the one shared with (a summarized conversation starts as the last one
// did, and would hold all of it for its first lines), or when it would
// take more than shareSegs pieces.
func sharedSegs(body []byte, kept [][][]byte) [][]byte {
	whole := [][]byte{body}
	if len(body) < shareMin {
		return whole
	}
	var best [][]byte
	bestN := 0
	// newest first: a conversation's last request is found before the
	// shorter ones it grew from, which then can't share more and aren't
	// compared, so a body is compared about once in all
	for i := len(kept) - 1; i >= 0; i-- {
		if segsLen(kept[i]) <= bestN {
			continue
		}
		if n := segsPrefix(kept[i], body); n > bestN {
			best, bestN = kept[i], n
		}
	}
	if bestN < shareMin || bestN < len(body)/2 || bestN < segsLen(best)/2 {
		return whole
	}
	var segs [][]byte
	for n, s := bestN, 0; n > 0; s++ {
		k := min(len(best[s]), n)
		segs = append(segs, best[s][:k:k])
		n -= k
	}
	if bestN < len(body) {
		segs = append(segs, bytes.Clone(body[bestN:]))
	}
	if len(segs) > shareSegs {
		return whole
	}
	return segs
}

func segsLen(segs [][]byte) (n int) {
	for _, s := range segs {
		n += len(s)
	}
	return n
}

// segsPrefix is how many bytes at b's start segs, joined, starts with.
func segsPrefix(segs [][]byte, b []byte) int {
	n := 0
	for _, s := range segs {
		m := commonPrefix(s, b[n:])
		n += m
		if m < len(s) {
			break
		}
	}
	return n
}

// PromptEntry is one item of a prompt's part with its text: the card's
// item, unfolded — every turn and every tool, not the latest or largest
// promptItems.
type PromptEntry struct {
	Name   string        `json:"name"`
	Tag    string        `json:"tag,omitempty"`
	N      int           `json:"n,omitempty"`
	Tokens int           `json:"tokens"`
	Pieces []PromptPiece `json:"pieces,omitempty"`
}

// PromptText is a part of a request's prompt, item by item, with the text
// when an item is asked for.
type PromptText struct {
	ID    int64         `json:"id"`
	Kind  string        `json:"kind"`
	Items []PromptEntry `json:"items"`
	// Kept is how many requests' text is kept, for the GUI to say so
	Kept int `json:"kept"`
	// From is "archive" when the text was read from the request archive's
	// copy, the body having left memory (wangbinyq on Discord); "" from
	// memory
	From string `json:"from,omitempty"`
}

// PromptKept is how many requests' text the trace keeps.
const PromptKept = promptBodies

// PromptText is the part kind of request id's prompt, item by item, in the
// card's order: the turns oldest first, the rest largest first. Each
// entry's text is there when withText; false when the request's body is no
// longer kept, or its prompt can't be read.
func (s *Server) PromptText(id int64, kind string, withText bool) (PromptText, bool) {
	return s.PromptTextWithPolicy(settings.ReadRequestTextPolicy(), id, kind, withText)
}

// PromptTextWithPolicy reuses the HTTP reader's snapshot.
func (s *Server) PromptTextWithPolicy(policy settings.RequestTextPolicy, id int64, kind string, withText bool) (PromptText, bool) {
	if policy.Hidden {
		return PromptText{}, false
	}
	kb, done, ok := s.trace.keptBodyOf(id)
	defer done()
	if !ok || !slices.Contains(partOrder, kind) {
		return PromptText{}, false
	}
	if kb.body == nil && kb.plan != nil {
		lean, images := leanImages(kb.plan.build(), true)
		defer letGoImages(images)
		kb.body, kb.images = retainedPromptBody(lean), images
		if kb.body == nil {
			return PromptText{}, false
		}
	}
	if kb.plain {
		// masked here, not on the request's way (#3973); kept masked for
		// the next read
		if kb.body = maskedCopy(context.Background(), kb.body); kb.body == nil {
			return PromptText{}, false
		}
		if !policy.Use(func() { s.trace.maskedBody(id, kb.body, kb.images) }) {
			return PromptText{}, false
		}
	}
	tokens := 0
	s.trace.mu.Lock()
	for _, r := range s.trace.routes {
		if r.ID == id && r.Prompt != nil {
			tokens = r.Prompt.Sent()
		}
	}
	s.trace.mu.Unlock()
	result, ok := promptTextOf(kb.from, kb.body, id, kind, withText, tokens)
	if !policy.Use(nil) {
		return PromptText{}, false
	}
	return result, ok
}

// ArchivedPromptText is PromptText read from the request archive's copy of
// request id's body, for a request whose body has left memory (wangbinyq
// on Discord: the card said the text was gone with the archive on). The
// archive keeps the body as the agent sent it, its secrets taken out; it
// is masked here as the body in memory is, so the card shows no more from
// the archive than from memory. tokens is the route's prompt as counted,
// less what was added on its way (Prompt.Sent), to scale the sizes as the
// card does. One masked body is kept, in memory, for the item clicked
// next. False when the body can't be read: the
// archive kept only its start, or masking failed.
func ArchivedPromptText(from provider.Protocol, body []byte, id int64, kind string, withText bool, tokens int) (PromptText, bool) {
	return ArchivedPromptTextWithPolicy(settings.ReadRequestTextPolicy(), from, body, id, kind, withText, tokens)
}

// ArchivedPromptTextWithPolicy reuses the preview policy from the archive read.
func ArchivedPromptTextWithPolicy(policy settings.RequestTextPolicy, from provider.Protocol, body []byte, id int64, kind string, withText bool, tokens int) (PromptText, bool) {
	if !slices.Contains(partOrder, kind) {
		return PromptText{}, false
	}
	body, done, ok := archivedMasked(policy, id, body)
	defer done()
	if !ok {
		return PromptText{}, false
	}
	pt, ok := promptTextOf(from, body, id, kind, withText, tokens)
	if !policy.Use(nil) {
		return PromptText{}, false
	}
	pt.From = "archive"
	return pt, ok
}

const archivedBodyTTL = 30 * time.Minute

type archivedBodyCache struct {
	sync.Mutex
	id     int64
	sum    [32]byte
	body   []byte
	images []int64
	when   time.Time
	ttl    time.Duration
	now    func() time.Time
	sweep  expirySweep
}

func (c *archivedBodyCache) sweepExpired(gen uint64) {
	c.Lock()
	defer c.Unlock()
	if !c.sweep.fire(gen) || c.body == nil || c.ttl <= 0 {
		return
	}
	age := c.now().Sub(c.when)
	if age > c.ttl {
		c.dropLocked()
		return
	}
	c.sweep.arm(c.ttl-age, c.sweepExpired)
}

func (c *archivedBodyCache) dropLocked() {
	letGoImages(c.images)
	c.id, c.sum, c.body, c.images, c.when = 0, [32]byte{}, nil, nil, time.Time{}
	c.sweep.stop()
}

// lastArchived is the archived body last masked for the card, so opening
// its items one by one masks it once. It holds the pictures it names.
var lastArchived = archivedBodyCache{ttl: archivedBodyTTL, now: time.Now}

// archivedMasked is body lean and masked, its pictures held for the
// reader until done is called.
func archivedMasked(policy settings.RequestTextPolicy, id int64, body []byte) (masked []byte, done func(), ok bool) {
	none := func() {}
	if policy.Hidden || len(body) == 0 {
		return nil, none, false
	}
	sum := sha256.Sum256(body)
	var cached []byte
	var cachedImages []int64
	// Invalidation holds the policy lock before taking the cache lock.
	if !policy.Use(func() {
		lastArchived.Lock()
		defer lastArchived.Unlock()
		if lastArchived.id != id || lastArchived.sum != sum || lastArchived.body == nil {
			return
		}
		now := lastArchived.now()
		if lastArchived.ttl > 0 && now.Sub(lastArchived.when) > lastArchived.ttl {
			lastArchived.dropLocked()
			return
		}
		lastArchived.when = now
		cached, cachedImages = lastArchived.body, lastArchived.images
		holdImages(cachedImages)
	}) {
		return nil, none, false
	}
	if cached != nil {
		return cached, func() { letGoImages(cachedImages) }, true
	}

	// Masking may read settings and invoke SDK code. It runs outside both locks.
	body, images := leanImages(body, true)
	if len(body) > promptBodyMax {
		letGoImages(images)
		return nil, none, false
	}
	if masked = maskedCopy(context.Background(), body); masked == nil {
		letGoImages(images)
		return nil, none, false
	}
	if retained := retainedPromptBody(masked); retained != nil {
		if !policy.Use(func() {
			lastArchived.Lock()
			defer lastArchived.Unlock()
			old := lastArchived.images
			holdImages(images) // the cache owns a separate reference from this reader
			lastArchived.id, lastArchived.sum, lastArchived.body, lastArchived.images, lastArchived.when = id, sum, retained, images, lastArchived.now()
			if lastArchived.ttl > 0 {
				lastArchived.sweep.arm(lastArchived.ttl, lastArchived.sweepExpired)
			}
			letGoImages(old)
		}) {
			letGoImages(images)
			return nil, none, false
		}
		masked = retained
	} else if !policy.Use(nil) {
		letGoImages(images)
		return nil, none, false
	}
	return masked, func() { letGoImages(images) }, true
}

// promptTextOf is the part kind of a prompt read from body, its sizes
// scaled to tokens, the prompt as the vendor counted it.
func promptTextOf(from provider.Protocol, body []byte, id int64, kind string, withText bool, tokens int) (PromptText, bool) {
	b, ok := promptPieces(from, body)
	if !ok {
		return PromptText{}, false
	}
	// the sizes as the card shows them: scaled to what the vendor counted
	est := 0
	for _, m := range b.parts {
		for _, it := range m {
			est += it.Tokens
		}
	}
	scale := 1.0
	if tokens > 0 && est > 0 {
		scale = float64(tokens) / float64(est)
	}
	out := PromptText{ID: id, Kind: kind, Items: []PromptEntry{}, Kept: promptBodies}
	for key, it := range b.parts[kind] {
		e := PromptEntry{Name: it.Name, Tag: it.Tag, Tokens: int(float64(it.Tokens)*scale + 0.5)}
		if it.N > 1 && (it.Tag == "mcp" || it.Tag == "namespace" || it.Tag == "result") {
			e.N = it.N
		}
		if withText {
			for _, pc := range b.pieces[kind+"\x00"+itemKey(key.tag, key.name)] {
				e.Pieces = append(e.Pieces, pc.read())
			}
		}
		out.Items = append(out.Items, e)
	}
	if kind == PartChat {
		slices.SortFunc(out.Items, func(a, b PromptEntry) int {
			x, errX := strconv.Atoi(a.Name)
			y, errY := strconv.Atoi(b.Name)
			if errX != nil || errY != nil { // "compacted" goes first
				return boolInt(errY != nil) - boolInt(errX != nil)
			}
			return x - y
		})
	} else {
		slices.SortFunc(out.Items, func(a, b PromptEntry) int {
			if a.Tokens != b.Tokens {
				return b.Tokens - a.Tokens
			}
			return strings.Compare(a.Name, b.Name)
		})
	}
	return out, true
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// read is the piece with its JSON laid out to be read: indented, or a
// string's text when the JSON is a string.
func (pc PromptPiece) read() PromptPiece {
	if pc.img != nil {
		pc.Src = promptImageSrc(pc.img)
		pc.img = nil
	}
	if pc.raw == nil {
		return pc
	}
	raw := bytes.TrimSpace(pc.raw)
	pc.raw = nil
	var s string
	if json.Unmarshal(raw, &s) == nil {
		// a call's arguments sent as a JSON string, as chat completions
		// does: what the string holds, laid out when it is JSON too
		var out bytes.Buffer
		if json.Indent(&out, []byte(s), "", "  ") == nil {
			pc.Text = out.String()
		} else {
			pc.Text = s
		}
		return pc
	}
	var out bytes.Buffer
	if json.Indent(&out, raw, "", "  ") == nil {
		pc.Text = out.String()
	} else {
		pc.Text = string(raw)
	}
	return pc
}

// promptImageSrc is an image's source as a data: URL the GUI can draw: an
// Anthropic source ({type: base64, media_type, data}), an image_url (a
// string, or {url}) or Gemini's inlineData ({mimeType, data}). "" for an
// image that is a link, a file id, or anything but base64 PNG, JPEG, GIF
// or WebP: the GUI never fetches a picture from elsewhere, and an SVG
// could carry script.
func promptImageSrc(raw []byte) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return dataImage(s)
	}
	var src struct {
		URL       string `json:"url"`
		MediaType string `json:"media_type"`
		MimeType  string `json:"mimeType"`
		Data      string `json:"data"`
	}
	if json.Unmarshal(raw, &src) != nil {
		return ""
	}
	if src.URL != "" {
		return dataImage(src.URL)
	}
	mt := src.MediaType
	if mt == "" {
		mt = src.MimeType
	}
	return dataImage("data:" + mt + ";base64," + src.Data)
}

// dataImage is u when it is a base64 data: URL of a picture the GUI
// draws, else "".
func dataImage(u string) string {
	head, data, ok := strings.Cut(u, ",")
	if !ok || data == "" {
		return ""
	}
	switch strings.ToLower(head) {
	case "data:image/png;base64", "data:image/jpeg;base64", "data:image/jpg;base64",
		"data:image/gif;base64", "data:image/webp;base64":
	default:
		return ""
	}
	if ref, isRef := strings.CutPrefix(data, imageRef); isRef {
		// a picture a lean body kept apart (leanImages), written
		// straight into the URL
		var written bool
		if u, written, ok = keptImageURL(head+",", ref); !ok {
			return ""
		}
		if written {
			return u
		}
		data = u[len(head)+1:]
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '+' || c == '/' || c == '=') {
			return ""
		}
	}
	return u
}

// promptPieces reads a request's prompt keeping each item's text.
func promptPieces(from provider.Protocol, body []byte) (b *promptBuilder, ok bool) {
	defer func() {
		if recover() != nil {
			b, ok = nil, false
		}
	}()
	b = newPromptBuilder()
	b.keep, b.pieces = true, map[string][]PromptPiece{}
	switch from {
	case provider.Anthropic:
		ok = b.anthropic(body)
	case provider.Responses:
		ok = b.responses(body)
	case provider.Chat:
		ok = b.chatCompletions(body)
	case provider.Gemini:
		ok = b.gemini(body)
	}
	return b, ok
}
