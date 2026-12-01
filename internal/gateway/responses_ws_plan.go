package gateway

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tidwall/gjson"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/claudeseal"
	"github.com/yetone/magpie/internal/plugin"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/usage"
)

type socketTurnPlanKey struct{}

func withSocketTurnPlan(ctx context.Context, plan *socketTurnPlan) context.Context {
	return context.WithValue(ctx, socketTurnPlanKey{}, plan)
}

func socketTurnPlanOf(r *http.Request) *socketTurnPlan {
	if r == nil {
		return nil
	}
	plan, _ := r.Context().Value(socketTurnPlanKey{}).(*socketTurnPlan)
	return plan
}

// socketSessionCapPlan is a turn the socket built and whose body still
// represents that plan. Leave other bodies and rejected lengths to the
// ordinary reader so admission cannot hide a body error.
func socketSessionCapPlan(r *http.Request, limit int64) *socketTurnPlan {
	reader, ok := r.Body.(*socketPlanReader)
	if !ok || reader.r != nil {
		return nil
	}
	plan := socketTurnPlanOf(r)
	if plan == nil || reader.plan != plan || !plan.textClean ||
		r.ContentLength != int64(plan.logicalLen) || r.ContentLength > limit {
		return nil
	}
	if enc := strings.TrimSpace(r.Header.Get("Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil
	}
	return plan
}

type codexShapeWitnessKey struct{}

// codexShapeWitness carries the canonical input digests already computed by
// codexShape during a non-plan Codex WebSocket turn (such as the first turn)
// back to keepCanonical so extendHeldTurnPrefix does not re-decode and re-hash
// every fresh item via codexSocketItem after ServeHTTP returns.
type codexShapeWitness struct {
	freshSpan  []byte
	priorCount int
	freshCount int

	mu      sync.Mutex
	sums    []itemSum
	rawSums []itemSum
	ok      bool
}

func newCodexShapeWitness(built builtTurn, priorCount int) *codexShapeWitness {
	if !built.canonical || built.fallback != nil || built.freshCount <= 0 {
		return nil
	}
	if built.freshRange.start < 0 || built.freshRange.end > len(built.body) || built.freshRange.end <= built.freshRange.start {
		return nil
	}
	return &codexShapeWitness{
		freshSpan:  built.body[built.freshRange.start:built.freshRange.end],
		priorCount: priorCount,
		freshCount: built.freshCount,
	}
}

func withCodexShapeWitness(ctx context.Context, w *codexShapeWitness) context.Context {
	return context.WithValue(ctx, codexShapeWitnessKey{}, w)
}

func codexShapeWitnessOf(ctx context.Context) *codexShapeWitness {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(codexShapeWitnessKey{}).(*codexShapeWitness)
	return w
}

func canonicalFreshSpanMatches(freshSpan []byte, items []json.RawMessage) bool {
	if len(items) == 0 || len(freshSpan) == 0 {
		return false
	}
	first, last := items[0], items[len(items)-1]
	if len(first) > 0 && len(last) > 0 &&
		&first[0] == &freshSpan[0] &&
		&last[len(last)-1] == &freshSpan[len(freshSpan)-1] {
		return true
	}
	off := 0
	for i, it := range items {
		if i > 0 {
			if off >= len(freshSpan) || freshSpan[off] != ',' {
				return false
			}
			off++
		}
		if off+len(it) > len(freshSpan) || !bytes.Equal(freshSpan[off:off+len(it)], it) {
			return false
		}
		off += len(it)
	}
	return off == len(freshSpan)
}

func recordCodexShapeWitness(ctx context.Context, s *codexTurnShape) {
	if s == nil || s.fields == nil || len(s.input) == 0 || len(s.sums) != len(s.input) {
		return
	}
	w := codexShapeWitnessOf(ctx)
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ok || len(w.freshSpan) == 0 || len(s.input) != w.priorCount+w.freshCount {
		return
	}
	if !canonicalFreshSpanMatches(w.freshSpan, s.input[w.priorCount:]) {
		return
	}
	w.sums = s.sums[w.priorCount:]
	if w.priorCount < len(s.rawSums) {
		w.rawSums = s.rawSums[w.priorCount:]
	} else {
		w.rawSums = nil
	}
	w.ok = true
}

func (w *codexShapeWitness) take() (sums, rawSums []itemSum, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ok {
		return nil, nil, false
	}
	return w.sums, w.rawSums, true
}

func (w *codexShapeWitness) clear() {
	w.mu.Lock()
	w.freshSpan = nil
	w.sums = nil
	w.rawSums = nil
	w.ok = false
	w.mu.Unlock()
}

func canonicalWireBytes(items []json.RawMessage) int {
	if len(items) == 0 {
		return 0
	}
	n := len(items) - 1
	for _, it := range items {
		n += len(it)
	}
	return n
}

// socketTurnPlanObserver, set by tests, receives each lazy turn plan built on
// CodexPath+"/responses" so tests can verify 0/1 materialization causally.
var socketTurnPlanObserver func(*socketTurnPlan)

// heldTurnPrefix caches incremental per-item checks and digests across the
// immutable canonical prefix of a heldTurn. Each new turn extends it by
// scanning only the newly added fresh items and reply items.
type heldTurnPrefix struct {
	textClean       bool
	codexClean      bool
	hasSpawnTrigger bool
	toolLoopMarks   int
	toolLoopEscape  bool
	hasDataImage    bool

	sums    []itemSum
	rawSums []itemSum
	sumsOK  bool

	replied       bool
	sysDir        string
	msgDir        string
	updatedEffort string
}

// socketTurnPlan represents a canonical continuation POST on
// CodexPath+"/responses" without allocating the monolithic POST body unless a
// fallback, transform, hook, loop guard, or HTTP retry actually needs []byte.
type socketTurnPlan struct {
	prior heldTurn

	prefix   []byte // `{...,"input":[` (post client_metadata strip)
	suffix   []byte // `],...}`
	envelope []byte // prefix + suffix, a valid JSON object with "input":[]

	freshRun   []byte // owned canonical comma-joined fresh items
	freshCount int
	freshBytes int

	preStripLen int
	logicalLen  int

	turnID        string
	turnState     string
	responsesLite bool

	rawModel string
	model    string

	textClean       bool
	codexClean      bool
	hasSpawnTrigger bool
	toolLoopMarks   int
	toolLoopEscape  bool
	hasDataImage    bool

	freshTextClean       bool
	freshCodexClean      bool
	freshHasSpawnTrigger bool
	freshToolLoopMarks   int
	freshToolLoopEscape  bool
	freshHasDataImage    bool
	freshSums            []itemSum
	freshRawSums         []itemSum
	freshSumsOK          bool

	replied       bool
	sysDir        string
	msgDir        string
	updatedEffort string

	once             sync.Once
	materialized     []byte
	materializeCount atomic.Int64
}

func (p *socketTurnPlan) materialize() []byte {
	p.once.Do(func() {
		p.materializeCount.Add(1)
		dst := make([]byte, 0, p.logicalLen)
		dst = append(dst, p.prefix...)
		if p.prior.canonCount > 0 {
			dst = appendCanonicalItems(dst, p.prior.items[:p.prior.canonCount])
		}
		if len(p.freshRun) > 0 {
			if p.prior.count() > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, p.freshRun...)
		}
		dst = append(dst, p.suffix...)
		p.materialized = dst
	})
	return p.materialized
}

func (p *socketTurnPlan) materializedCount() int64 {
	return p.materializeCount.Load()
}

func (p *socketTurnPlan) mayLoop() bool {
	return p.toolLoopMarks >= toolLoopRepeats || p.toolLoopEscape
}

func (p *socketTurnPlan) eachInputItem(fn func(item []byte) bool) {
	for _, run := range p.prior.items[:p.prior.canonCount] {
		if !eachCanonicalItem(run, fn) {
			return
		}
	}
	if len(p.freshRun) > 0 {
		eachCanonicalItem(p.freshRun, fn)
	}
}

func (p *socketTurnPlan) conversationID(in http.Header) string {
	for _, h := range sessionHeaders {
		if v := sessionIn(in, h); v != "" {
			return v
		}
	}
	// The ordinary ID prefers Messages or Contents to Input. These
	// fields, if present, are already complete in the small envelope.
	var fields conversationIDFields
	_ = decodeJSONView(p.envelope, &fields)
	if len(elementsOf(fields.Messages)) != 0 || len(elementsOf(fields.Contents)) != 0 {
		return conversationID(in, p.envelope)
	}
	items := make([]json.RawMessage, 0, p.prior.count()+p.freshCount)
	p.eachInputItem(func(it []byte) bool {
		items = append(items, it)
		return true
	})
	if len(items) == 0 {
		return conversationID(in, p.materialize())
	}
	opening := [][]byte{items[0]}
	for i, it := range items {
		var r struct {
			Role string `json:"role"`
		}
		if decodeJSONView(it, &r) == nil && r.Role == "user" {
			opening = conversationOpening(items[i:], false)
			break
		}
	}
	h := sha256.New()
	if len(opening) == 1 {
		h.Write(opening[0])
	} else {
		w := bufio.NewWriterSize(h, 512)
		for i, msg := range opening {
			if i > 0 {
				w.WriteByte('\n')
			}
			writeOpening(w, msg)
		}
		w.Flush()
	}
	return "magpie-" + hex.EncodeToString(h.Sum(nil)[:12])
}

func (p *socketTurnPlan) convOf(in http.Header) string {
	if sessionOf(in) != "" {
		return ""
	}
	return p.conversationID(in)
}

// keptTurnPlan is an immutable, socket-free snapshot kept by trace.bodies for
// on-demand PromptText reads without allocating the monolithic POST upfront.
type keptTurnPlan struct {
	prefix     []byte
	suffix     []byte
	runs       []json.RawMessage
	logicalLen int
}

func (p *socketTurnPlan) promptSnapshot() *keptTurnPlan {
	runs := make([]json.RawMessage, 0, p.prior.canonCount+1)
	runs = append(runs, p.prior.items[:p.prior.canonCount]...)
	if len(p.freshRun) > 0 {
		runs = append(runs, p.freshRun)
	}
	return &keptTurnPlan{
		prefix:     p.prefix,
		suffix:     p.suffix,
		runs:       runs,
		logicalLen: p.logicalLen,
	}
}

func (kp *keptTurnPlan) build() []byte {
	dst := make([]byte, 0, kp.logicalLen)
	dst = append(dst, kp.prefix...)
	dst = appendCanonicalItems(dst, kp.runs)
	dst = append(dst, kp.suffix...)
	return dst
}

func (p *socketTurnPlan) workDir() string {
	var q struct {
		Instructions string `json:"instructions"`
	}
	_ = decodeJSONView(p.envelope, &q)
	dir := workDirIn(q.Instructions, "", callerForms)
	if p.sysDir != "" {
		dir = p.sysDir
	}
	if p.msgDir != "" {
		dir = p.msgDir
	}
	return dir
}

func (p *socketTurnPlan) requestEffort() string {
	var v struct {
		Reasoning *struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if decodeJSONView(p.envelope, &v) != nil || v.Reasoning == nil {
		return ""
	}
	if p.updatedEffort != "" {
		return p.updatedEffort
	}
	return v.Reasoning.Effort
}

// codexShapeFor builds the upstream codexTurnShape from the envelope fields
// and cached prefix digests plus the small fresh item digests, avoiding both
// full POST materialization and re-hashing of prior history.
func (p *socketTurnPlan) codexShapeFor(key string) (*codexTurnShape, bool) {
	if p.prior.prefix == nil {
		return nil, false
	}
	top := make(map[string]json.RawMessage, 8)
	repeatedInput := false
	eachMemberIn(p.envelope, nil, func(k, value []byte) bool {
		name, _ := unquoteJSON(k)
		if name == "input" && top[name] != nil {
			repeatedInput = true
		}
		top[name] = value
		return true
	})
	if _, ok := top["previous_response_id"]; ok {
		return nil, false
	}
	if repeatedInput {
		return &codexTurnShape{}, true
	}
	fields := map[string]string{}
	remaining := codexKeepFieldBytes
	for k, v := range top {
		switch k {
		case "input", "client_metadata", "stream_options":
			continue
		}
		remaining -= len(k) + len(v)
		if remaining < 0 || len(fields) == codexKeepFieldCount {
			if !p.prior.prefix.sumsOK || !p.freshSumsOK {
				return nil, false
			}
			return &codexTurnShape{}, true
		}
		var b bytes.Buffer
		if json.Compact(&b, v) != nil {
			return nil, false
		}
		fields[k] = b.String()
	}
	if !p.prior.prefix.sumsOK || !p.freshSumsOK {
		return nil, false
	}
	total := len(p.prior.prefix.sums) + len(p.freshSums)
	sums := make([]itemSum, 0, total)
	sums = append(sums, p.prior.prefix.sums...)
	sums = append(sums, p.freshSums...)

	rawCap := min(total, codexKeepRawInputMax)
	rawSums := make([]itemSum, 0, rawCap)
	if len(p.prior.prefix.rawSums) > 0 {
		rawSums = append(rawSums, p.prior.prefix.rawSums[:min(len(p.prior.prefix.rawSums), rawCap)]...)
	}
	if rem := rawCap - len(rawSums); rem > 0 && len(p.freshRawSums) > 0 {
		rawSums = append(rawSums, p.freshRawSums[:min(len(p.freshRawSums), rem)]...)
	}
	return &codexTurnShape{
		fields:  fields,
		sums:    sums,
		rawSums: rawSums,
	}, true
}

// deltaFrame constructs the upstream response.create delta frame directly from
// prefix, freshRun, and suffix when shape continues k's last turn. The output
// is byte-identical to codexCreate(k.delta(withClientMetadata(fullBody, meta), shape)).
func (p *socketTurnPlan) deltaFrame(k *codexKept, req *http.Request, shape *codexTurnShape) ([]byte, bool) {
	if !gjson.GetBytes(p.envelope, "stream").Bool() || gjson.GetBytes(p.envelope, "type").Exists() {
		return nil, false
	}
	if k.replyID == "" || k.fields == nil || shape.fields == nil || len(shape.fields) != len(k.fields) {
		return nil, false
	}
	for f, v := range k.fields {
		if shape.fields[f] != v {
			return nil, false
		}
	}
	if len(shape.sums) < len(k.input) {
		return nil, false
	}
	for i, sum := range k.input {
		if shape.sums[i] != sum {
			return nil, false
		}
	}
	n := len(k.input)
	for i, sum := range k.output {
		if n < len(shape.sums) && shape.sums[n] == sum {
			n++
			continue
		}
		if k.copilot && i < len(k.sealed) && k.sealed[i] {
			continue
		}
		return nil, false
	}
	priorCount := p.prior.count()
	var deltaItems []byte
	switch {
	case n == priorCount:
		deltaItems = p.freshRun
	case n > priorCount:
		skip := n - priorCount
		seen := 0
		var buf []byte
		eachCanonicalItem(p.freshRun, func(it []byte) bool {
			if seen >= skip {
				if len(buf) > 0 {
					buf = append(buf, ',')
				}
				buf = append(buf, it...)
			}
			seen++
			return true
		})
		deltaItems = buf
	default:
		// Matched fewer items than prior holds; fall back to full body delta.
		return nil, false
	}

	out := make([]byte, 0, len(p.prefix)+len(deltaItems)+len(p.suffix))
	out = append(out, p.prefix...)
	out = append(out, deltaItems...)
	out = append(out, p.suffix...)

	if meta := codexSocketMeta(req); len(meta) > 0 {
		var ok bool
		if out, ok = withClientMetadata(out, meta); !ok {
			return nil, false
		}
	}
	id, _ := json.Marshal(k.replyID)
	return codexCreate(withField(out, "previous_response_id", id)), true
}

func codexSocketMeta(req *http.Request) map[string]string {
	meta := map[string]string{}
	if v := req.Header.Get("X-Codex-Turn-State"); v != "" {
		meta["x-codex-turn-state"] = v
	}
	if strings.EqualFold(req.Header.Get("X-OpenAI-Internal-Codex-Responses-Lite"), "true") {
		meta["ws_request_header_x_openai_internal_codex_responses_lite"] = "true"
	}
	return meta
}

// buildTurnPlan builds a segmented canonical continuation plan when prior is
// fully canonical with an up-to-date prefix passport and all top-level fields
// and fresh items encode on the canonical fast path.
func buildTurnPlan(q map[string]json.RawMessage, prior heldTurn, fresh []json.RawMessage, hasClientMetadata bool) (*socketTurnPlan, bool) {
	if !prior.canonical() || prior.prefix == nil || prior.count() == 0 {
		return nil, false
	}
	q["input"] = nil
	var keyBuf [16]string
	keys := keyBuf[:0]
	if len(q) > len(keyBuf) {
		keys = make([]string, 0, len(q))
	}
	envSize := 4
	for k, raw := range q {
		envSize += len(k) + escapedSize(raw) + 4
		keys = append(keys, k)
	}
	slices.Sort(keys)

	envelope := make([]byte, 0, envSize)
	envelope = append(envelope, '{')
	prefixLen := -1
	ok := true
	for i, k := range keys {
		if i > 0 {
			envelope = append(envelope, ',')
		}
		if envelope, ok = appendJSONKey(envelope, k, true); !ok {
			return nil, false
		}
		envelope = append(envelope, ':')
		if k != "input" {
			if envelope, ok = appendRawJSON(envelope, q[k], true, 1); !ok {
				return nil, false
			}
			continue
		}
		envelope = append(envelope, '[')
		prefixLen = len(envelope)
		envelope = append(envelope, ']')
	}
	if prefixLen < 0 {
		return nil, false
	}
	envelope = append(envelope, '}')

	var freshRun []byte
	var freshBytes int
	if len(fresh) > 0 {
		freshCap := 0
		for _, raw := range fresh {
			freshCap += escapedSize(raw) + 1
		}
		buf := make([]byte, 0, freshCap)
		if buf, ok = appendTurnItems(buf, fresh, false); !ok {
			return nil, false
		}
		freshBytes = len(buf) - (len(fresh) - 1)
		// The trace and socket history retain this run after compaction.
		if cap(buf) > 2*len(buf) {
			buf = bytes.Clone(buf)
		}
		freshRun = buf[:len(buf):len(buf)]
	}

	sep := 0
	if len(freshRun) > 0 {
		sep = 1
	}
	preStripLen := len(envelope) + prior.canonWireBytes + sep + len(freshRun)

	var turnID, turnState string
	var responsesLite bool
	if hasClientMetadata {
		turnID = gjson.GetBytes(envelope, "client_metadata.turn_id").String()
		if v := gjson.GetBytes(envelope, `client_metadata.x-codex-turn-state`).String(); v != "" {
			turnState = v
			stripped := withoutClientMetadata(envelope, "x-codex-turn-state")
			delta := len(stripped) - len(envelope)
			if prefixLen+delta < 0 || prefixLen+delta > len(stripped) {
				return nil, false
			}
			prefixLen += delta
			envelope = stripped
		}
		if prefixLen < 1 || prefixLen >= len(envelope) || envelope[prefixLen-1] != '[' || envelope[prefixLen] != ']' {
			return nil, false
		}
		if strings.EqualFold(gjson.GetBytes(envelope, `client_metadata.ws_request_header_x_openai_internal_codex_responses_lite`).String(), "true") {
			responsesLite = true
		}
	}

	// The trace snapshot keeps slices of the envelope after the socket
	// closes. A compact field can have come from a much larger raw value.
	if cap(envelope) > 2*len(envelope) {
		envelope = bytes.Clone(envelope)
	}

	var mv struct {
		Model string `json:"model"`
	}
	if decodeJSONView(envelope, &mv) != nil {
		return nil, false
	}

	prefix := envelope[:prefixLen:prefixLen]
	suffix := envelope[prefixLen:len(envelope):len(envelope)]
	logicalLen := len(envelope) + prior.canonWireBytes + sep + len(freshRun)

	// Scan envelope (tiny: top-level fields with "input":[]).
	envTextClean := !needsText(envelope)
	envCodexClean := !longCallID.Match(envelope) &&
		!bodyHas(envelope, `"compaction`) &&
		!bodyHas(envelope, claudeseal.Mark) &&
		!bodyHas(envelope, `"web_search_call"`) &&
		!codexEnvelopeToolNamesBad(envelope)
	envHasDataImage := bytes.Contains(envelope, []byte("data:")) || bytes.Contains(envelope, []byte("base64"))
	envSpawnTrigger := (bodyHas(envelope, `"spawn_agent"`) && bodyHas(envelope, "Available model overrides")) ||
		hasSpawnCatalog(envelope)
	envToolLoopMarks := bytes.Count(envelope, []byte(`_output"`))
	envToolLoopEscape := bodyHasJSONEscape(envelope, "_outputweb_search_call") || bodyHas(envelope, `"web_search_call"`)

	// Scan only fresh items (typically 1-2 small items).
	p := &socketTurnPlan{
		prior:           prior,
		prefix:          prefix,
		suffix:          suffix,
		envelope:        envelope,
		freshRun:        freshRun,
		freshCount:      len(fresh),
		freshBytes:      freshBytes,
		preStripLen:     preStripLen,
		logicalLen:      logicalLen,
		turnID:          turnID,
		turnState:       turnState,
		responsesLite:   responsesLite,
		rawModel:        mv.Model,
		freshTextClean:  true,
		freshCodexClean: true,
		freshSumsOK:     true,
		replied:         prior.prefix.replied,
		sysDir:          prior.prefix.sysDir,
		msgDir:          prior.prefix.msgDir,
		updatedEffort:   prior.prefix.updatedEffort,
	}
	if len(freshRun) > 0 {
		p.freshSums = make([]itemSum, 0, len(fresh))
		if len(prior.prefix.rawSums) < codexKeepRawInputMax {
			rem := codexKeepRawInputMax - len(prior.prefix.rawSums)
			p.freshRawSums = make([]itemSum, 0, min(len(fresh), rem))
		}
		rawLimit := codexKeepRawInputMax - len(prior.prefix.rawSums)
		eachCanonicalItem(freshRun, func(it []byte) bool {
			if needsText(it) {
				p.freshTextClean = false
			}
			if codexItemNeedsTransform(it) {
				p.freshCodexClean = false
			}
			if codexItemHasSpawnTrigger(it) {
				p.freshHasSpawnTrigger = true
			}
			p.freshToolLoopMarks += bytes.Count(it, []byte(`_output"`))
			if !p.freshToolLoopEscape && (bodyHasJSONEscape(it, "_outputweb_search_call") || bodyHas(it, `"web_search_call"`)) {
				p.freshToolLoopEscape = true
			}
			if !p.freshHasDataImage && (bytes.Contains(it, []byte("data:")) || bytes.Contains(it, []byte("base64"))) {
				p.freshHasDataImage = true
			}
			if len(p.freshRawSums) < rawLimit {
				p.freshRawSums = append(p.freshRawSums, sha256.Sum256(it))
			}
			if p.freshSumsOK {
				if sum, ok := codexSocketItem(it); ok {
					p.freshSums = append(p.freshSums, sum)
				} else {
					p.freshSumsOK = false
				}
			}
			scanWorkDirItem(it, &p.replied, &p.sysDir, &p.msgDir, &p.updatedEffort)
			return true
		})
	}

	p.textClean = prior.prefix.textClean && envTextClean && p.freshTextClean
	p.codexClean = prior.prefix.codexClean && envCodexClean && p.freshCodexClean
	p.hasSpawnTrigger = prior.prefix.hasSpawnTrigger || envSpawnTrigger || p.freshHasSpawnTrigger
	p.toolLoopMarks = prior.prefix.toolLoopMarks + envToolLoopMarks + p.freshToolLoopMarks
	p.toolLoopEscape = prior.prefix.toolLoopEscape || envToolLoopEscape || p.freshToolLoopEscape
	p.hasDataImage = prior.prefix.hasDataImage || envHasDataImage || p.freshHasDataImage
	return p, true
}

func newHeldTurnPrefix(prior *heldTurnPrefix, extraItems int) *heldTurnPrefix {
	out := &heldTurnPrefix{
		textClean:  true,
		codexClean: true,
		sumsOK:     true,
	}
	if prior != nil {
		out.textClean = prior.textClean
		out.codexClean = prior.codexClean
		out.hasSpawnTrigger = prior.hasSpawnTrigger
		out.toolLoopMarks = prior.toolLoopMarks
		out.toolLoopEscape = prior.toolLoopEscape
		out.hasDataImage = prior.hasDataImage
		out.sumsOK = prior.sumsOK
		out.replied = prior.replied
		out.sysDir = prior.sysDir
		out.msgDir = prior.msgDir
		out.updatedEffort = prior.updatedEffort
		if prior.sumsOK {
			out.sums = make([]itemSum, len(prior.sums), len(prior.sums)+extraItems)
			copy(out.sums, prior.sums)
		}
		if len(prior.rawSums) > 0 {
			rawCap := min(len(prior.rawSums)+extraItems, codexKeepRawInputMax)
			out.rawSums = make([]itemSum, len(prior.rawSums), rawCap)
			copy(out.rawSums, prior.rawSums)
		}
	} else if extraItems > 0 {
		out.sums = make([]itemSum, 0, extraItems)
		out.rawSums = make([]itemSum, 0, min(extraItems, codexKeepRawInputMax))
	}
	return out
}

func (p *heldTurnPrefix) addItemChecks(it []byte) {
	if p.textClean && needsText(it) {
		p.textClean = false
	}
	if p.codexClean && codexItemNeedsTransform(it) {
		p.codexClean = false
	}
	if !p.hasSpawnTrigger && codexItemHasSpawnTrigger(it) {
		p.hasSpawnTrigger = true
	}
	p.toolLoopMarks += bytes.Count(it, []byte(`_output"`))
	if !p.toolLoopEscape && (bodyHasJSONEscape(it, "_outputweb_search_call") || bodyHas(it, `"web_search_call"`)) {
		p.toolLoopEscape = true
	}
	if !p.hasDataImage && (bytes.Contains(it, []byte("data:")) || bytes.Contains(it, []byte("base64"))) {
		p.hasDataImage = true
	}
	scanWorkDirItem(it, &p.replied, &p.sysDir, &p.msgDir, &p.updatedEffort)
}

func (p *heldTurnPrefix) addItem(it []byte) {
	p.addItemChecks(it)
	if len(p.rawSums) < codexKeepRawInputMax {
		p.rawSums = append(p.rawSums, sha256.Sum256(it))
	}
	if p.sumsOK {
		if sum, ok := codexSocketItem(it); ok {
			p.sums = append(p.sums, sum)
		} else {
			p.sumsOK = false
			p.sums = nil
		}
	}
}

func extendHeldTurnPrefix(prior *heldTurnPrefix, freshRun []byte, freshCount int, reply []json.RawMessage) *heldTurnPrefix {
	return extendHeldTurnPrefixWithSums(prior, freshRun, freshCount, nil, nil, false, reply)
}

func extendHeldTurnPrefixWithSums(prior *heldTurnPrefix, freshRun []byte, freshCount int, freshSums, freshRawSums []itemSum, haveSums bool, reply []json.RawMessage) *heldTurnPrefix {
	out := newHeldTurnPrefix(prior, freshCount+len(reply))
	if len(freshRun) > 0 {
		wantRaw := min(freshCount, max(0, codexKeepRawInputMax-len(out.rawSums)))
		if haveSums && len(freshSums) == freshCount && len(freshRawSums) == wantRaw {
			if out.sumsOK {
				out.sums = append(out.sums, freshSums...)
			}
			if wantRaw > 0 {
				out.rawSums = append(out.rawSums, freshRawSums...)
			}
			eachCanonicalItem(freshRun, func(it []byte) bool {
				out.addItemChecks(it)
				return true
			})
		} else {
			eachCanonicalItem(freshRun, func(it []byte) bool {
				out.addItem(it)
				return true
			})
		}
	}
	for _, it := range reply {
		out.addItem(it)
	}
	return out
}

func extendHeldTurnPrefixPrepared(prior *heldTurnPrefix, plan *socketTurnPlan, reply []json.RawMessage) *heldTurnPrefix {
	out := newHeldTurnPrefix(prior, plan.freshCount+len(reply))
	out.textClean = out.textClean && plan.freshTextClean
	out.codexClean = out.codexClean && plan.freshCodexClean
	out.hasSpawnTrigger = out.hasSpawnTrigger || plan.freshHasSpawnTrigger
	out.toolLoopMarks += plan.freshToolLoopMarks
	out.toolLoopEscape = out.toolLoopEscape || plan.freshToolLoopEscape
	out.hasDataImage = out.hasDataImage || plan.freshHasDataImage
	out.replied = plan.replied
	out.sysDir = plan.sysDir
	out.msgDir = plan.msgDir
	out.updatedEffort = plan.updatedEffort
	if out.sumsOK {
		if plan.freshSumsOK {
			out.sums = append(out.sums, plan.freshSums...)
		} else {
			out.sumsOK = false
			out.sums = nil
		}
	}
	if rem := codexKeepRawInputMax - len(out.rawSums); rem > 0 && len(plan.freshRawSums) > 0 {
		out.rawSums = append(out.rawSums, plan.freshRawSums[:min(len(plan.freshRawSums), rem)]...)
	}
	for _, it := range reply {
		out.addItem(it)
	}
	return out
}

// eachCanonicalItem iterates comma-separated canonical JSON values in run.
func eachCanonicalItem(run []byte, fn func(item []byte) bool) bool {
	for i := 0; i < len(run); {
		i = skipJSONSpace(run, i)
		if i >= len(run) {
			return true
		}
		end := skipJSONValue(run, i)
		if end <= i {
			return true
		}
		if !fn(run[i:end:end]) {
			return false
		}
		i = skipJSONSpace(run, end)
		if i >= len(run) || run[i] != ',' {
			return true
		}
		i++
	}
	return true
}

// codexItemNeedsTransform reports whether any Codex /responses input normalizer
// or check could mutate or route this input item.
func codexItemNeedsTransform(it []byte) bool {
	if bodyHas(it, `"tool_search_call"`) || bodyHas(it, `"custom_tool_call"`) {
		typ, _ := stringBytes(memberOrNil(it, "type"))
		prefix := openaiItemPrefix[string(typ)]
		id, _ := stringBytes(memberOrNil(it, "id"))
		if prefix != "" && len(id) > 0 && !hasPrefix(id, prefix) {
			return true
		}
	}
	if bodyHas(it, `"call_id"`) && longCallID.Match(it) {
		return true
	}
	if bodyHas(it, `"id"`) {
		id, _ := stringBytes(memberOrNil(it, "id"))
		if len(id) > itemIDCap || len(id) > 0 && !safeID(id) {
			return true
		}
	}
	if codexInputItemChanges(it, false, false) {
		return true
	}
	if bodyHas(it, `"compaction`) {
		return true
	}
	if bodyHas(it, claudeseal.Mark) {
		return true
	}
	if bodyHas(it, `"web_search_call"`) {
		return true
	}
	if typ, _ := stringBytes(memberOrNil(it, "type")); len(typ) > 0 {
		switch string(typ) {
		case "function_call", "custom_tool_call":
			if name := gjson.GetBytes(it, "name"); name.Type == gjson.String && provider.CodexToolName(name.String()) != name.String() {
				return true
			}
		case "additional_tools", "tool_search_output":
			if codexToolsResultBad(gjson.GetBytes(it, "tools")) {
				return true
			}
		}
	}
	if itemCitesWithoutOffsets(it) {
		return true
	}
	return false
}

func codexItemHasSpawnTrigger(it []byte) bool {
	return bodyHas(it, `"spawn_agent"`) ||
		bodyHas(it, "tool_search_output") ||
		bodyHas(it, "additional_tools") ||
		hasSpawnCatalog(it)
}

func codexToolsResultBad(ts gjson.Result) bool {
	bad := false
	ts.ForEach(func(_, t gjson.Result) bool {
		switch t.Get("type").String() {
		case "function", "custom":
			if n := t.Get("name"); n.Type == gjson.String && provider.CodexToolName(n.String()) != n.String() {
				bad = true
			}
		case "namespace":
			if codexToolsResultBad(t.Get("tools")) {
				bad = true
			}
		}
		return !bad
	})
	return bad
}

func codexEnvelopeToolNamesBad(envelope []byte) bool {
	if tools := gjson.GetBytes(envelope, "tools"); tools.Exists() && codexToolsResultBad(tools) {
		return true
	}
	if tc := gjson.GetBytes(envelope, "tool_choice"); tc.IsObject() {
		switch tc.Get("type").String() {
		case "function", "custom":
			if n := tc.Get("name"); n.Type == gjson.String && provider.CodexToolName(n.String()) != n.String() {
				return true
			}
		case "allowed_tools":
			if codexToolsResultBad(tc.Get("tools")) {
				return true
			}
		}
	}
	return false
}

// mayHaveWorkDirRaw reports whether raw JSON content could decode to text
// accepted by workDirIn's fast guard ("irectory: ", "<cwd>", "CWD:"). Any \u
// escape falls through so JSON-escaped markers such as \u003ccwd\u003e still
// decode through responsesParts. Multipart system/developer content bypasses
// this raw prefilter in scanWorkDirItem because text(parts) joins adjacent text
// parts into a single string before workDirIn runs.
func mayHaveWorkDirRaw(raw []byte) bool {
	return bytes.Contains(raw, []byte("irectory: ")) ||
		bytes.Contains(raw, []byte("<cwd>")) ||
		bytes.Contains(raw, []byte("CWD:")) ||
		bytes.Contains(raw, []byte(`\u`))
}

// scanWorkDirItem updates incremental workDir and configuration_update effort
// state from one canonical Responses input item, matching readResponsesFor.
func scanWorkDirItem(raw []byte, replied *bool, sysDir, msgDir, updatedEffort *string) {
	trimmed := trimJSON(raw)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		scanWorkDirItemSlow(raw, replied, sysDir, msgDir, updatedEffort)
		return
	}
	var typRaw, roleRaw, contentRaw []byte
	slow := false
	eachMember(trimmed, func(k, v []byte) bool {
		switch string(k) {
		case `"type"`:
			if typRaw != nil {
				slow = true
				return false
			}
			typRaw = v
		case `"role"`:
			if roleRaw != nil {
				slow = true
				return false
			}
			roleRaw = v
		case `"content"`:
			if contentRaw != nil {
				slow = true
				return false
			}
			contentRaw = v
		default:
			if bytes.IndexByte(k, '\\') >= 0 {
				slow = true
				return false
			}
			if len(k) == 6 && (bytes.EqualFold(k, []byte(`"type"`)) || bytes.EqualFold(k, []byte(`"role"`))) ||
				len(k) == 9 && bytes.EqualFold(k, []byte(`"content"`)) {
				slow = true
				return false
			}
		}
		return true
	})
	var typ, role []byte
	if !slow && len(typRaw) > 0 && string(typRaw) != "null" {
		var ok bool
		if typ, ok = stringBytes(typRaw); !ok {
			slow = true
		}
	}
	if !slow && len(roleRaw) > 0 && string(roleRaw) != "null" {
		var ok bool
		if role, ok = stringBytes(roleRaw); !ok {
			slow = true
		}
	}
	if slow {
		scanWorkDirItemSlow(raw, replied, sysDir, msgDir, updatedEffort)
		return
	}
	if string(role) == "assistant" || hasPrefix(typ, "function_call") ||
		hasPrefix(typ, "custom_tool_call") || hasPrefix(typ, "tool_search") ||
		string(typ) == "reasoning" {
		*replied = true
	}
	switch {
	case string(typ) == "message" || (len(typ) == 0 && len(role) > 0):
		if string(role) == "assistant" {
			return
		}
		isSystem := string(role) == "system" || string(role) == "developer"
		if !mayHaveWorkDirRaw(contentRaw) {
			if !isSystem {
				return
			}
			trimmedContent := trimJSON(contentRaw)
			if len(trimmedContent) == 0 || trimmedContent[0] != '[' {
				return
			}
		}
		parts := responsesParts(contentRaw)
		if isSystem {
			t := text(parts)
			if t == "" {
				return
			}
			if *replied {
				if d := workDirIn("<system-reminder>\n"+t+"\n</system-reminder>", "", turnForms); d != "" {
					*msgDir = d
				}
			} else {
				if d := workDirIn(t, "", callerForms); d != "" {
					*sysDir = d
				}
			}
			return
		}
		for _, p := range parts {
			if p.Kind == Text {
				if d := workDirIn(p.Text, "", turnForms); d != "" {
					*msgDir = d
				}
			}
		}
	case string(typ) == "agent_message":
		if !mayHaveWorkDirRaw(contentRaw) {
			return
		}
		for _, p := range responsesParts(contentRaw) {
			if p.Kind == Text {
				if d := workDirIn(p.Text, "", turnForms); d != "" {
					*msgDir = d
				}
			}
		}
	case string(typ) == "configuration_update":
		if u := updateEffort(raw); u != "" {
			*updatedEffort = u
		}
	}
}

func scanWorkDirItemSlow(raw []byte, replied *bool, sysDir, msgDir, updatedEffort *string) {
	var it struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if decodeJSONView(raw, &it) != nil {
		return
	}
	if it.Role == "assistant" || strings.HasPrefix(it.Type, "function_call") ||
		strings.HasPrefix(it.Type, "custom_tool_call") || strings.HasPrefix(it.Type, "tool_search") ||
		it.Type == "reasoning" {
		*replied = true
	}
	switch {
	case it.Type == "message" || (it.Type == "" && it.Role != ""):
		if it.Role == "assistant" {
			return
		}
		parts := responsesParts(it.Content)
		if it.Role == "system" || it.Role == "developer" {
			t := text(parts)
			if t == "" {
				return
			}
			if *replied {
				if d := workDirIn("<system-reminder>\n"+t+"\n</system-reminder>", "", turnForms); d != "" {
					*msgDir = d
				}
			} else {
				if d := workDirIn(t, "", callerForms); d != "" {
					*sysDir = d
				}
			}
			return
		}
		for _, p := range parts {
			if p.Kind == Text {
				if d := workDirIn(p.Text, "", turnForms); d != "" {
					*msgDir = d
				}
			}
		}
	case it.Type == "agent_message":
		for _, p := range responsesParts(it.Content) {
			if p.Kind == Text {
				if d := workDirIn(p.Text, "", turnForms); d != "" {
					*msgDir = d
				}
			}
		}
	case it.Type == "configuration_update":
		if u := updateEffort(raw); u != "" {
			*updatedEffort = u
		}
	}
}

// socketPlanReader lazily materializes a socketTurnPlan only if an HTTP client
// or fallback actually reads the request body as an io.Reader.
type socketPlanReader struct {
	plan *socketTurnPlan
	r    *bytes.Reader
}

func (sr *socketPlanReader) Read(p []byte) (int, error) {
	if sr.r == nil {
		sr.r = bytes.NewReader(sr.plan.materialize())
	}
	return sr.r.Read(p)
}

func (*socketPlanReader) Close() error { return nil }

func codexKeepKeyPlan(req *http.Request, plan *socketTurnPlan) string {
	sid, tid := req.Header.Get("Session-Id"), req.Header.Get("Thread-Id")
	if sid == "" && tid == "" {
		if sid = gjson.GetBytes(plan.envelope, "prompt_cache_key").String(); sid == "" {
			return ""
		}
	}
	return codexKeepKeyOf(req, sid, tid)
}

func promptOfPlan(plan *socketTurnPlan) (p *Prompt) {
	defer func() {
		if recover() != nil {
			p = nil
		}
	}()
	b := newPromptBuilder()
	if !b.responsesPlan(plan) {
		return nil
	}
	return b.prompt()
}

func (b *promptBuilder) responsesPlan(plan *socketTurnPlan) bool {
	var req struct {
		Instructions json.RawMessage   `json:"instructions"`
		Tools        []json.RawMessage `json:"tools"`
		Previous     string            `json:"previous_response_id"`
		Model        string            `json:"model"`
	}
	if decodeJSONView(plan.envelope, &req) != nil {
		return false
	}
	b.from, b.model = provider.Responses, req.Model
	b.held = req.Previous != ""
	var ins string
	if decodeJSONView(req.Instructions, &ins) == nil && ins != "" {
		b.systemText(ins, "prompt")
	}
	for _, t := range req.Tools {
		b.responsesTool(t)
	}
	plan.eachInputItem(func(it []byte) bool {
		b.responsesItem(it)
		return true
	})
	return true
}

func (s *Server) inspectPromptPlan(policy settings.RequestTextPolicy, tr *Route, plan *socketTurnPlan, plain bool) (wait func() *Prompt) {
	ch := make(chan *Prompt, 1)
	go func() {
		p := promptOfPlan(plan)
		if p != nil {
			s.trace.keepPromptBodyPlan(policy, tr.ID, provider.Responses, plan, plain)
			s.trace.update(tr, func(t *Route) {
				p = anchored(s.trace.routes, t, p)
				if t.Prompt == nil {
					t.Prompt = livePrompt(p, t.window)
				}
			})
		}
		ch <- p
	}()
	var p *Prompt
	got := false
	return func() *Prompt {
		if !got {
			p, got = <-ch, true
		}
		return p
	}
}

func titlePromptDigestPlan(plan *socketTurnPlan) string {
	var digest string
	i := 0
	plan.eachInputItem(func(raw []byte) bool {
		i++
		if i > 32 {
			return false
		}
		item := gjson.ParseBytes(raw)
		if item.Get("role").String() == "assistant" {
			return false
		}
		if item.Get("role").String() != "user" {
			return true
		}
		text := strings.TrimSpace(titleUserText(item.Get("content"), false))
		if strings.HasPrefix(text, "<environment_context>") || strings.HasPrefix(text, "<user_instructions>") || strings.HasPrefix(text, "# AGENTS.md instructions for ") || strings.HasPrefix(text, "<external_codex_apps_open_page>") {
			return true
		}
		if text == "" {
			return false
		}
		digest = promptDigest(text)
		return false
	})
	return digest
}

func (p *titlePrompts) observePlan(r *http.Request, plan *socketTurnPlan, m sessionMetadata, kind string, at time.Time) *TitleLink {
	if agentOf(r) != "codex" || !local(r) || callerOf(r).via != "" || m.Installation == "" || len(m.Installation) > 128 || m.Source == "subagent" || kind != "" {
		return nil
	}
	id := sessionOf(r.Header)
	if id == "" {
		return nil
	}
	scope := promptDigest(m.Installation)
	if scope == "" {
		return nil
	}
	p.Lock()
	key := scope + ":" + id
	if e := p.first[key]; e != nil {
		p.recent.MoveToBack(e)
		p.Unlock()
		return nil
	}
	p.Unlock()
	link := TitleLink{Scope: scope, Prompt: titlePromptDigestPlan(plan)}
	p.Lock()
	defer p.Unlock()
	if e := p.first[key]; e != nil {
		p.recent.MoveToBack(e)
		return nil
	}
	if len(p.first) >= titlePromptLimit {
		e := p.recent.Front()
		old := e.Value.(titlePrompt)
		delete(p.first, old.Link.Scope+":"+old.Session)
		promptKey := old.Link.Scope + ":" + old.Link.Prompt
		candidates := p.byPrompt[promptKey]
		for i, candidate := range candidates {
			if candidate.Session == old.Session {
				candidates = append(candidates[:i], candidates[i+1:]...)
				break
			}
		}
		if len(candidates) == 0 {
			delete(p.byPrompt, promptKey)
		} else {
			p.byPrompt[promptKey] = candidates
		}
		p.recent.Remove(e)
	}
	if p.first == nil {
		p.first = make(map[string]*list.Element)
	}
	entry := titlePrompt{Session: id, Time: at, Link: link}
	p.first[key] = p.recent.PushBack(entry)
	if link.Prompt == "" {
		return nil
	}
	if p.byPrompt == nil {
		p.byPrompt = make(map[string][]titlePrompt)
	}
	p.byPrompt[scope+":"+link.Prompt] = append(p.byPrompt[scope+":"+link.Prompt], entry)
	return &link
}

// tryCodexBackendPlan serves a canonical continuation on CodexPath+"/responses"
// without materializing a monolithic POST body whenever every guard confirms
// native Codex passthrough requires no rewrites, hooks, recording, or masking.
// Returning false leaves the request untouched for the standard readRequestBody path.
func (s *Server) tryCodexBackendPlan(w http.ResponseWriter, r *http.Request, rest string, plan *socketTurnPlan) bool {
	if r.Method != http.MethodPost || rest != "/responses" || apiKey(r.Header) || r.Header.Get(AccountHeader) != "" {
		return false
	}
	if enc := r.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return false
	}
	most := s.codexLimitOf()
	if most <= 0 {
		most = defaultBodyLimit
	}
	if int64(plan.logicalLen) > most {
		return false
	}
	var q struct {
		Model string `json:"model"`
	}
	if decodeRequest(plan.envelope, &q) != nil {
		return false
	}
	model, err := validateModel(q.Model)
	if err != nil || model != q.Model || model == "" || strings.Contains(model, "/") {
		return false
	}
	if !plan.textClean || !plan.codexClean || plan.hasSpawnTrigger || plan.mayLoop() || !streamOf(plan.envelope) {
		return false
	}
	if set := provider.CodexServiceTier(); set != "" && (fromCodex(r.Header) || agentOf(r) == "codex") {
		return false
	}
	if access.Caller(r.Context()).ServiceTier != "" {
		return false
	}
	if !codexTierPasses(plan.envelope) {
		return false
	}
	meta := requestSessionMetadata(r.Header, plan.envelope)
	kind := requestCallKind(r.Header, meta)
	if s.codexResumeTo(r, agentOf(r), kind, model, meta) != "" {
		return false
	}
	if isTitleKind(kind) || isDescriptionKind(kind) || isSummaryKind(kind) || isCommitKind(kind) || isPredictionKind(kind) {
		return false
	}
	if codexSuggestionsTo(r, agentOf(r), kind, model) != "" {
		return false
	}
	if usage.PurposeOf(kind) == "kind:collab_spawn" || isMemoryKind(kind) {
		return false
	}
	if _, off := codexNativeOff(model); off {
		return false
	}
	if _, ok := codexAccounts(r, model); ok {
		return false
	}
	if MaskRoute(settings.Shared().RedactRouteTo) && !codexRouteUnmasked(nil) {
		return false
	}
	if settings.Shared().GatewayConversations && sessionOf(r.Header) != "" {
		return false
	}
	if plugin.HasGateway() || s.selectGateway(r).HasHooks() {
		return false
	}
	if _, held := codexHeld(codexHoldKey(provider.CodexBase, nil), time.Now()); held {
		return false
	}
	if !codexRouteUnmasked(nil) {
		maskCtx, m, maskErr := maskingFor(maskedFor(r.Context(), provider.Provider{ID: "codex"}, "", false, nil))
		if m != nil || maskErr != nil || checkExtensionMasking(maskCtx) != nil {
			return false
		}
	}
	if err := bodyRoom.take(r.Context(), int64(plan.logicalLen)); err != nil {
		w.Header().Set("Connection", "close") // the request body was not read
		writeError(w, provider.Responses, http.StatusServiceUnavailable, err.Error())
		return true
	}
	plan.model = model
	noteAsked(r.Context(), model)
	s.codexLeads.saw(r, kind, model)
	withGatewaySession(w, r)
	s.codexUpstreamWithPlan(w, r, rest, nil, nil, plan)
	return true
}
