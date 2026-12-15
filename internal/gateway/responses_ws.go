package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/tidwall/gjson"
)

// Responses over a WebSocket, as Codex speaks it to its own provider
// (codex-rs codex-api/src/endpoint/responses_websocket.rs and
// core/src/client.rs at openai/codex 2f1e4f9). Codex opens one socket
// for a session and sends each turn on it as a text frame, the HTTP
// body with "type":"response.create" added; the reply comes back as one
// text frame for each event the HTTP route streams. On a socket it has
// had a reply on, Codex names that reply (previous_response_id) and
// sends only what came after it, where over HTTP it sends the whole
// conversation every turn, images and all (#4058, kevinzhow and
// neighbads on X). magpie answered the upgrade 426 (a87dc1ff2), which
// has Codex use HTTP for the session.
//
// Each response.create is served as the POST it stands for: the request
// the socket was opened with is made again, with the frame as its body,
// and sent through the whole handler the upgrade came in on (socketEntry):
// the allow list, the key and its limits, the Origin and Host checks,
// routing, failover, usage and the log judge every turn as they judge an
// HTTP one, and a key turned off ends the next turn, not the socket.
//
// The conversation a turn continues is the socket's own: each reply's
// input and output, kept while the socket is active and dropped after
// responsesSocketTurnIdle idle (Codex says store false on
// every request, and OpenAI's socket keeps the last response for the
// connection all the same). A turn naming one is given the conversation
// whole before it is sent, so what serves it, a provider or another
// account, sees what it would over HTTP. An id the socket doesn't hold
// is answered previous_response_not_found, on which Codex opens a new
// socket and sends the conversation whole.

// socketOriginKey holds the request a socket was opened with.
type socketOriginKey struct{}

type socketOrigin struct {
	ctx context.Context // the request's own, before any guard's
	req *http.Request   // as it arrived: URL, Host, RemoteAddr, headers
	via http.Handler    // where it arrived, which each turn goes through
}

// wantsSocket: r asks for a WebSocket.
func wantsSocket(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// socketEntry is where a request reaches the gateway (Front, Handler): a
// socket's turns are sent through it again, as they arrived.
func socketEntry(next http.Handler) http.Handler {
	var self http.Handler
	self = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wantsSocket(r) && r.Context().Value(socketOriginKey{}) == nil {
			o := &socketOrigin{ctx: r.Context(), req: r.Clone(r.Context()), via: self}
			r = r.WithContext(context.WithValue(r.Context(), socketOriginKey{}, o))
		}
		next.ServeHTTP(w, r)
	})
	return self
}

const (
	// socketKeep is how many replies a socket holds: Codex names only the
	// last, and a warmup's before its first turn
	socketKeep = 2
	// socketErrMax is the most of an error reply sent on
	socketErrMax = 1 << 20

	socketQueueFrames   = 8
	socketQueueBytes    = 64 << 20
	socketOverflowGrace = time.Second
	socketWriteTimeout  = time.Minute
)

// responsesSocketTurnIdle is how long an idle socket keeps its held turn
// history and turn state while no turn is in flight.
var responsesSocketTurnIdle = 15 * time.Minute

// clientSockets are the sockets being served, which end with the gateway.
type clientSockets struct {
	mu      sync.Mutex
	m       map[*responsesSocket]bool
	closing bool
	done    chan struct{} // closed when the last one ends while closing
}

func (cs *clientSockets) add(s *responsesSocket) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing {
		return false
	}
	if cs.m == nil {
		cs.m = map[*responsesSocket]bool{}
	}
	cs.m[s] = true
	return true
}

func (cs *clientSockets) ending() bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.closing
}

func (cs *clientSockets) remove(s *responsesSocket) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.m, s)
	if cs.closing && len(cs.m) == 0 && cs.done != nil {
		close(cs.done)
		cs.done = nil
	}
}

// drain ends every socket once its turn in flight is answered, and waits
// for them until ctx ends, when the rest are cut. Codex opens a new one
// for its next turn, to the gateway serving the port then, and sends the
// conversation whole on it.
func (cs *clientSockets) drain(ctx context.Context) {
	cs.mu.Lock()
	cs.closing = true
	var done chan struct{}
	if len(cs.m) > 0 {
		done = make(chan struct{})
		cs.done = done
	}
	all := make([]*responsesSocket, 0, len(cs.m))
	for s := range cs.m {
		all = append(all, s)
	}
	cs.mu.Unlock()
	for _, s := range all {
		s.goingAway()
	}
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
		for _, s := range all {
			s.c.CloseNow()
		}
	}
}

// heldTurn is one reply a socket holds: the conversation up to and
// with it. itemBytes counts the compact, escaped items without separators.
// items[:canonCount] are canonical, comma-joined runs of one or more items
// already encoded at input depth; items[canonCount:] are individual raw items.
type heldTurn struct {
	id             string
	items          []json.RawMessage
	canonCount     int
	canonWireBytes int
	itemCount      int
	itemBytes      int
	prefix         *heldTurnPrefix
}

func (t heldTurn) count() int {
	if t.itemCount > 0 {
		return t.itemCount
	}
	return len(t.items)
}

func (t heldTurn) canonical() bool {
	return len(t.items) > 0 && t.canonCount == len(t.items)
}

type responsesSocket struct {
	s      *Server
	o      *socketOrigin
	path   string
	c      *websocket.Conn
	ctx    context.Context
	live   context.Context // the socket's, for writes (send)
	cancel context.CancelFunc

	writeMu     sync.Mutex
	writeCtx    context.Context
	writeCancel context.CancelFunc
	writeUntil  time.Time
	turns       []heldTurn // the newest last

	// the turn state the last reply said, and the turn it is for
	// (client_metadata.turn_id): Codex continues a turn on its socket by
	// previous_response_id and sends no state, the socket being the
	// routing, while magpie sends each request on whole; the state goes
	// with each later request of that turn, as Codex sends it over HTTP
	stateTurn, turnState string

	mu      sync.Mutex
	away    bool // the gateway is ending: close after this turn
	turning bool

	// reasoned: the upgrade said x-reasoning-included (reasoning_included.go)
	reasoned bool

	// for the log
	frames, continued int
	got, sent         int64
}

// serveResponsesSocket serves a WebSocket upgrade on a Responses route,
// and false when r didn't come through socketEntry.
func (s *Server) serveResponsesSocket(w http.ResponseWriter, r *http.Request) bool {
	o, _ := r.Context().Value(socketOriginKey{}).(*socketOrigin)
	if o == nil {
		return false
	}
	// a browser's page from another site is turned away (the Origin
	// check here is the library's: Origin's host must be the Host); the
	// guards the upgrade passed judged it already
	if s.sockets.ending() {
		http.Error(w, "magpie is restarting", http.StatusServiceUnavailable)
		return true
	}
	// Codex reads whether a reply's usage counts every turn's reasoning
	// on the upgrade's reply alone, for every request on the socket: said
	// for the conversation's last turn, as magpie said it over HTTP
	// (reasoning_included.go); a turn that ends saying otherwise closes
	// the socket after it
	reasonedSaid := false
	if fromCodex(r.Header) || agentOf(r) == "codex" {
		if reasonedSaid = reasonedThreadSays(codexThreadOf(r.Header)); reasonedSaid {
			w.Header().Set(reasoningIncludedHeader, "true")
		}
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover})
	if err != nil {
		log.Printf("responses socket from %s: %v", PeerText(r), err)
		return true
	}
	// a turn on a new socket is the conversation whole (codexBodyLimit)
	most := int64(defaultBodyLimit)
	if strings.HasPrefix(r.URL.Path, CodexPath+"/") {
		most = s.codexLimitOf()
	}
	c.SetReadLimit(most)
	sock := &responsesSocket{s: s, o: o, path: r.URL.Path, c: c, ctx: o.ctx, reasoned: reasonedSaid}
	if !s.sockets.add(sock) {
		c.Close(websocket.StatusGoingAway, "magpie is restarting")
		return true
	}
	defer s.sockets.remove(sock)
	sock.serve(int(min(most, socketQueueBytes)))
	if sock.frames > 0 {
		log.Printf("responses socket from %s ended: %d turns, %d continued, %d bytes received, %d sent on as whole requests",
			r.RemoteAddr, sock.frames, sock.continued, sock.got, sock.sent)
	}
	return true
}

func (rs *responsesSocket) goingAway() {
	rs.mu.Lock()
	rs.away = true
	idle := !rs.turning
	rs.mu.Unlock()
	if idle {
		// Close waits for the client's reply: not one socket after another
		go rs.c.Close(websocket.StatusGoingAway, "magpie is restarting")
	}
}

type socketMsg struct {
	data []byte
	err  error
}

func enqueueSocketFrame(queued []socketMsg, queuedBytes int, frame socketMsg, limit int) ([]socketMsg, int, bool) {
	if len(queued) >= socketQueueFrames {
		return queued, queuedBytes, false
	}
	if cap(frame.data) <= limit-queuedBytes {
		return append(queued, frame), queuedBytes + cap(frame.data), true
	}
	payload := int64(len(frame.data))
	for _, pending := range queued {
		payload += int64(len(pending.data))
	}
	if payload > int64(limit) {
		return queued, queuedBytes, false
	}
	for index := range queued {
		queued[index].data = compactSocketFrame(queued[index].data)
	}
	frame.data = compactSocketFrame(frame.data)
	return append(queued, frame), int(payload), true
}

func compactSocketFrame(data []byte) []byte {
	if cap(data) == len(data) {
		return data
	}
	compacted := make([]byte, len(data))
	copy(compacted, data)
	return compacted
}

func (rs *responsesSocket) serve(queueLimit int) {
	ctx, cancel := context.WithCancel(rs.ctx)
	defer cancel()
	defer rs.c.CloseNow()
	rs.live, rs.cancel = ctx, cancel
	in := make(chan socketMsg)
	go func() {
		for {
			typ, data, err := rs.c.Read(ctx)
			if err == nil && typ != websocket.MessageText {
				err = errors.New("binary frame")
				rs.c.Close(websocket.StatusUnsupportedData, "text frames only")
			}
			select {
			case in <- socketMsg{data, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var queued []socketMsg
	var queuedBytes int
	var idleTimer *time.Timer
	var idleC <-chan time.Time
	stopIdle := func() {
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
			idleC = nil
		}
	}
	defer stopIdle()
	defer rs.dropTurns()
	for {
		if ctx.Err() != nil {
			return
		}
		var m socketMsg
		if len(queued) > 0 {
			stopIdle()
			m = queued[0]
			queuedBytes -= cap(m.data)
			queued = slices.Delete(queued, 0, 1)
		} else {
			if idleTimer == nil && responsesSocketTurnIdle > 0 && (len(rs.turns) > 0 || rs.stateTurn != "") {
				idleTimer = time.NewTimer(responsesSocketTurnIdle)
				idleC = idleTimer.C
			}
			select {
			case m = <-in:
				stopIdle()
			case <-idleC:
				stopIdle()
				rs.dropTurns()
				continue
			case <-ctx.Done():
				return
			}
		}
		if m.err != nil {
			return
		}
		kind := gjson.GetBytes(m.data, "type").String()
		switch kind {
		case "response.create":
		case "response.interrupt":
			// nothing in flight: it ended before the ask came
			rs.write(ctx, interruptReply("response.interrupt.failed", gjson.GetBytes(m.data, "response_id").String()))
			continue
		default:
			rs.writeError(ctx, http.StatusBadRequest, "invalid_request_error", "unsupported_message",
				fmt.Sprintf("magpie serves response.create on this socket, not %q", kind), "type")
			continue
		}
		rs.mu.Lock()
		rs.turning = true
		rs.mu.Unlock()
		turnCtx, stop := context.WithCancel(ctx)
		t := &socketTurnRun{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			rs.turn(turnCtx, t, m.data)
		}()
		for waiting := true; waiting; {
			select {
			case <-done:
				waiting = false
			case n := <-in:
				if n.err != nil {
					// the client went: what is in flight ends with it
					stop()
					<-done
					return
				}
				if gjson.GetBytes(n.data, "type").String() != "response.interrupt" {
					var fits bool
					queued, queuedBytes, fits = enqueueSocketFrame(queued, queuedBytes, n, queueLimit)
					if !fits {
						stop()
						clear(queued)
						abort := time.AfterFunc(socketOverflowGrace, cancel)
						rs.c.Close(websocket.StatusTryAgainLater, "pending response frame limit reached")
						abort.Stop()
						<-done
						return
					}
					continue
				}
				id := gjson.GetBytes(n.data, "response_id").String()
				if !t.interrupt(id) {
					rs.write(ctx, interruptReply("response.interrupt.failed", id))
					continue
				}
				stop()
				<-done
				waiting = false
				rs.write(ctx, interruptReply("response.interrupt.accepted", id))
				// the reply ends as interrupted: Codex keeps none of it
				// (discard_partial_items) and waits for its end
				end, _ := json.Marshal(map[string]any{"type": "response.incomplete", "response": map[string]any{
					"id": id, "object": "response", "status": "incomplete",
					"incomplete_details": map[string]any{"reason": "interrupted"}, "output": []any{},
				}})
				rs.write(ctx, end)
			}
		}
		stop()
		rs.mu.Lock()
		rs.turning = false
		away := rs.away
		rs.mu.Unlock()
		if t.cut {
			// the reply ended before its end: as over HTTP, Codex asks
			// again, on a new socket, with the conversation whole
			rs.c.Close(websocket.StatusInternalError, "the reply ended before response.completed")
			return
		}
		if away {
			rs.c.Close(websocket.StatusGoingAway, "magpie is restarting")
			return
		}
		if all, told := t.reasoned.said(); told && all != rs.reasoned {
			// what the upgrade said of the usage is Codex's for the whole
			// socket: it opens another for its next request, whose
			// upgrade says it as it is now
			rs.c.Close(websocket.StatusNormalClosure, "the reply's usage is counted otherwise from here")
			return
		}
	}
}

func interruptReply(kind, id string) []byte {
	b, _ := json.Marshal(map[string]string{"type": kind, "response_id": id})
	return b
}

// write sends frame unless ctx, a turn's, has ended (interrupted, or the
// client gone). The write itself is under the socket's context: one whose
// context ends mid-write closes the socket, which an interrupt mustn't.
// A bounded write context is reused across frames while it has time left.
func (rs *responsesSocket) write(ctx context.Context, frame []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rs.writeMu.Lock()
	defer rs.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Until(rs.writeUntil) < socketWriteTimeout/2 {
		if rs.writeCancel != nil {
			rs.writeCancel()
		}
		rs.writeCtx, rs.writeCancel = context.WithTimeout(rs.live, socketWriteTimeout)
		rs.writeUntil, _ = rs.writeCtx.Deadline()
	}
	err := rs.c.Write(rs.writeCtx, websocket.MessageText, frame)
	if err != nil && rs.writeCtx.Err() == context.DeadlineExceeded {
		rs.cancel()
		rs.c.CloseNow()
	}
	return err
}

// writeError is an error frame as Codex reads one: the HTTP status and
// the error object an HTTP reply would have carried.
func (rs *responsesSocket) writeError(ctx context.Context, status int, typ, code, msg, param string) error {
	e := map[string]any{"type": typ, "code": code, "message": msg}
	if param != "" {
		e["param"] = param
	}
	b, _ := json.Marshal(map[string]any{"type": "error", "status": status, "error": e})
	return rs.write(ctx, b)
}

// socketTurnRun is what a turn in flight has said so far.
type socketTurnRun struct {
	mu            sync.Mutex
	ids           []string // the response ids it gave
	cut           bool     // its reply ended before its end
	interruptedID string   // an explicitly accepted interrupt, not a client disconnect
	reasoned      reasonedTurn
}

func (t *socketTurnRun) interrupt(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, have := range t.ids {
		if have == id {
			t.interruptedID = id
			return true
		}
	}
	return false
}

func (t *socketTurnRun) interrupted() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.interruptedID
}

// held is the conversation a reply the socket holds ends.
func (rs *responsesSocket) held(id string) (heldTurn, bool) {
	for i := len(rs.turns) - 1; i >= 0; i-- {
		if rs.turns[i].id == id {
			return rs.turns[i], true
		}
	}
	return heldTurn{}, false
}

func (rs *responsesSocket) dropTurns() {
	rs.mu.Lock()
	clear(rs.turns)
	rs.turns = nil
	rs.stateTurn = ""
	rs.turnState = ""
	rs.mu.Unlock()
}

// keep holds the reply id ends: the conversation before this turn (held
// already), the turn's own input and the reply's items. The input is
// copied out of the frame it was read from: a view kept it whole, with
// Codex's tools and instructions, on every turn a socket held, ~39 MB of
// a long session's live heap.
func (rs *responsesSocket) keep(id string, prior heldTurn, fresh, reply []json.RawMessage, freshBytes int) {
	rs.keepOwned(id, prior, ownItems(fresh), reply, freshBytes)
}

func (rs *responsesSocket) keepOwned(id string, prior heldTurn, fresh, reply []json.RawMessage, freshBytes int) {
	t := heldTurn{
		id:             id,
		items:          make([]json.RawMessage, 0, len(prior.items)+len(fresh)+len(reply)),
		canonCount:     prior.canonCount,
		canonWireBytes: prior.canonWireBytes,
		itemCount:      prior.count() + len(fresh) + len(reply),
		itemBytes:      prior.itemBytes + freshBytes + compactTurnItemBytes(reply),
	}
	t.items = append(t.items, prior.items...)
	t.items = append(t.items, fresh...)
	t.items = append(t.items, reply...)
	rs.remember(t)
}

func (rs *responsesSocket) remember(t heldTurn) {
	rs.turns = append(rs.turns, t)
	if len(rs.turns) > socketKeep {
		rs.turns = append(rs.turns[:0:0], rs.turns[len(rs.turns)-socketKeep:]...)
	}
}

func (rs *responsesSocket) keepWarmup(id string, prior heldTurn, fresh []json.RawMessage, freshBytes int, compact bool) {
	// A local warmup has no upstream reply to capture. Keep its input in the
	// same canonical form as a completed Codex turn so the first full send
	// can seed the kept socket and later deltas can skip rebuilding the POST.
	if rs.path == CodexPath+"/responses" && (prior.count() == 0 || prior.canonical() && prior.prefix != nil) {
		if len(fresh) == 0 {
			prior.id = id
			rs.remember(prior)
			return
		}
		separators := len(fresh) - 1
		if run, ok := appendTurnItems(make([]byte, 0, freshBytes+separators), fresh, false); ok {
			items := make([]json.RawMessage, 0, len(prior.items)+1)
			items = append(items, prior.items...)
			items = append(items, run[:len(run):len(run)])
			wireBytes := prior.canonWireBytes + len(run)
			if len(prior.items) > 0 {
				wireBytes++
			}
			rs.remember(heldTurn{
				id:             id,
				items:          items,
				canonCount:     len(items),
				canonWireBytes: wireBytes,
				itemCount:      prior.count() + len(fresh),
				itemBytes:      prior.itemBytes + len(run) - separators,
				prefix:         extendHeldTurnPrefix(prior.prefix, run, len(fresh), nil),
			})
			return
		}
	}
	if compact {
		rs.keepOwned(id, prior, compactSocketItems(fresh, freshBytes), nil, freshBytes)
		return
	}
	rs.keep(id, prior, fresh, nil, freshBytes)
}

func (rs *responsesSocket) keepBuilt(id string, prior heldTurn, built builtTurn, reply []json.RawMessage) {
	rs.keepBuiltWithWitness(id, prior, built, reply, nil)
}

func (rs *responsesSocket) keepBuiltWithWitness(id string, prior heldTurn, built builtTurn, reply []json.RawMessage, witness *codexShapeWitness) {
	if !built.canonical || built.fallback != nil {
		rs.keep(id, prior, built.fallback, reply, built.freshBytes)
		return
	}
	rs.keepCanonicalWithWitness(id, prior, built, reply, witness)
}

func (rs *responsesSocket) keepCanonical(id string, prior heldTurn, built builtTurn, reply []json.RawMessage) {
	rs.keepCanonicalWithWitness(id, prior, built, reply, nil)
}

func (rs *responsesSocket) keepCanonicalWithWitness(id string, prior heldTurn, built builtTurn, reply []json.RawMessage, witness *codexShapeWitness) {
	freshSpan := built.freshRange.end - built.freshRange.start
	freshEntries := 0
	if freshSpan > 0 {
		freshEntries = 1
	}
	replyBytes := compactTurnItemBytes(reply)
	t := heldTurn{
		id:         id,
		items:      make([]json.RawMessage, 0, len(prior.items)+freshEntries+len(reply)),
		canonCount: prior.canonCount,
		itemCount:  prior.count() + built.freshCount + len(reply),
		itemBytes:  prior.itemBytes + built.freshBytes,
	}
	t.items = append(t.items, prior.items...)
	var buf []byte
	if freshSpan+replyBytes > 0 {
		buf = make([]byte, 0, freshSpan+replyBytes)
	}
	if freshSpan > 0 {
		buf = append(buf, built.body[built.freshRange.start:built.freshRange.end]...)
		t.items = append(t.items, buf[:freshSpan:freshSpan])
	}
	allPriorCanonical := prior.canonCount == len(prior.items)
	if allPriorCanonical {
		t.canonCount = len(t.items)
	}
	if len(reply) > 0 {
		replyStart := len(buf)
		replyCanon := true
		for _, item := range reply {
			start := len(buf)
			var ok bool
			if buf, ok = appendRawJSON(buf, item, true, 2); !ok {
				replyCanon = false
				break
			}
			t.items = append(t.items, buf[start:len(buf):len(buf)])
		}
		if replyCanon {
			t.itemBytes += len(buf) - replyStart
			if allPriorCanonical {
				t.canonCount = len(t.items)
			}
		} else {
			t.items = t.items[:len(prior.items)+freshEntries]
			t.items = append(t.items, reply...)
			t.itemBytes += replyBytes
		}
	}
	t.canonWireBytes = canonicalWireBytes(t.items[:t.canonCount])
	if rs.path == CodexPath+"/responses" && t.canonical() && (prior.count() == 0 || prior.prefix != nil) {
		var freshSlice []byte
		if freshSpan > 0 {
			freshSlice = t.items[len(prior.items)]
		}
		replyCanonItems := t.items[len(prior.items)+freshEntries:]
		var freshSums, freshRawSums []itemSum
		var haveSums bool
		if witness != nil {
			freshSums, freshRawSums, haveSums = witness.take()
		}
		t.prefix = extendHeldTurnPrefixWithSums(prior.prefix, freshSlice, built.freshCount, freshSums, freshRawSums, haveSums, replyCanonItems)
	}
	rs.remember(t)
}

func (rs *responsesSocket) keepPlan(id string, prior heldTurn, plan *socketTurnPlan, reply []json.RawMessage) {
	freshEntries := 0
	if len(plan.freshRun) > 0 {
		freshEntries = 1
	}
	replyBytes := compactTurnItemBytes(reply)
	t := heldTurn{
		id:         id,
		items:      make([]json.RawMessage, 0, len(prior.items)+freshEntries+len(reply)),
		canonCount: prior.canonCount,
		itemCount:  prior.count() + plan.freshCount + len(reply),
		itemBytes:  prior.itemBytes + plan.freshBytes,
	}
	t.items = append(t.items, prior.items...)
	if len(plan.freshRun) > 0 {
		t.items = append(t.items, plan.freshRun)
	}
	allPriorCanonical := prior.canonCount == len(prior.items)
	if allPriorCanonical {
		t.canonCount = len(t.items)
	}
	if len(reply) > 0 {
		var buf []byte
		if replyBytes > 0 {
			buf = make([]byte, 0, replyBytes)
		}
		replyCanon := true
		for _, item := range reply {
			start := len(buf)
			var ok bool
			if buf, ok = appendRawJSON(buf, item, true, 2); !ok {
				replyCanon = false
				break
			}
			t.items = append(t.items, buf[start:len(buf):len(buf)])
		}
		if replyCanon {
			t.itemBytes += len(buf)
			if allPriorCanonical {
				t.canonCount = len(t.items)
			}
		} else {
			t.items = t.items[:len(prior.items)+freshEntries]
			t.items = append(t.items, reply...)
			t.itemBytes += replyBytes
		}
	}
	t.canonWireBytes = canonicalWireBytes(t.items[:t.canonCount])
	if rs.path == CodexPath+"/responses" && t.canonical() && prior.prefix != nil {
		replyCanonItems := t.items[len(prior.items)+freshEntries:]
		t.prefix = extendHeldTurnPrefixPrepared(prior.prefix, plan, replyCanonItems)
	}
	rs.remember(t)
}

// interruptedCalls is what an interrupted reply leaves of its delivered
// items (#8430): the tool calls the client may have run, whose results
// its next turn can name, and the reasoning items before the last of them,
// which a call is replayed with as a turn that wasn't interrupted has it
// (OpenAI refuses a call without its reasoning item). The reply's message
// output was discarded, and is not replayed.
func interruptedCalls(items []json.RawMessage) []json.RawMessage {
	isCall := func(item json.RawMessage) bool {
		return strings.HasSuffix(topGet(item, "type").String(), "_call") && topGet(item, "call_id").String() != ""
	}
	last := -1
	for i, item := range items {
		if isCall(item) {
			last = i
		}
	}
	var kept []json.RawMessage
	for _, item := range items[:last+1] {
		if isCall(item) || topGet(item, "type").String() == "reasoning" {
			kept = append(kept, item)
		}
	}
	return kept
}

// ownItems are items copied into one buffer of their own.
func ownItems(items []json.RawMessage) []json.RawMessage {
	n := 0
	for _, it := range items {
		n += len(it)
	}
	buf := make([]byte, 0, n)
	out := make([]json.RawMessage, len(items))
	for i, it := range items {
		buf = append(buf, it...)
		out[i] = buf[len(buf)-len(it) : len(buf) : len(buf)]
	}
	return out
}

func compactSocketItems(items []json.RawMessage, n int) []json.RawMessage {
	buf := make([]byte, 0, n)
	out := make([]json.RawMessage, len(items))
	for i, it := range items {
		start := len(buf)
		buf, _ = appendCompactJSON(buf, it, true, 0)
		out[i] = buf[start:len(buf):len(buf)]
	}
	return out
}

func warmupInputSize(prior heldTurn, fresh []json.RawMessage, limit int64) (freshBytes int, compact, fits bool) {
	left := limit - 2 - int64(max(0, prior.count()+len(fresh)-1))
	if left < 0 {
		return 0, false, false
	}
	if prior.canonCount > 0 {
		left -= int64(prior.itemBytes)
		if left < 0 {
			return 0, false, false
		}
	} else {
		for _, item := range prior.items {
			left -= compactJSONSize(item)
			if left < 0 {
				return 0, false, false
			}
		}
	}
	beforeFresh := left
	var rawSize int64
	for _, item := range fresh {
		left -= compactJSONSize(item)
		if left < 0 {
			return 0, false, false
		}
		rawSize += int64(len(item))
	}
	encodedSize := beforeFresh - left
	return int(encodedSize), rawSize > encodedSize, true
}

// turn serves one response.create.
func (rs *responsesSocket) turn(ctx context.Context, t *socketTurnRun, frame []byte) {
	ctx = withReasonedTurn(ctx, &t.reasoned)
	rs.frames++
	rs.got += int64(len(frame))
	var q map[string]json.RawMessage
	if decodeJSONView(frame, &q) != nil {
		rs.writeError(ctx, http.StatusBadRequest, "invalid_request_error", "invalid_json", "response.create is not a JSON object", "")
		return
	}
	_, fresh := prevInput(q["input"])
	if fresh == nil {
		rs.writeError(ctx, http.StatusBadRequest, "invalid_request_error", "invalid_value", "input is neither text nor a list of items", "input")
		return
	}
	var held heldTurn
	if raw := q["previous_response_id"]; len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var id string
		json.Unmarshal(raw, &id)
		prior, ok := rs.held(id)
		if !ok {
			// Codex opens a new socket and sends the conversation whole
			rs.writeError(ctx, http.StatusBadRequest, "invalid_request_error", "previous_response_not_found",
				"Previous response with id '"+id+"' not found.", "previous_response_id")
			return
		}
		held = prior
		rs.continued++
	}
	// a warmup (generate false) asks for no reply: Codex sends it with
	// the conversation ahead of its first turn, and that turn follows it
	var generate bool
	if raw := q["generate"]; len(raw) > 0 && json.Unmarshal(raw, &generate) == nil && !generate {
		limit := rs.s.bodyLimitOf()
		if strings.HasPrefix(rs.path, CodexPath+"/") {
			limit = rs.s.codexLimitOf()
		}
		freshBytes, compact, fits := warmupInputSize(held, fresh, limit)
		if !fits {
			const status = http.StatusRequestEntityTooLarge
			rs.writeError(ctx, status, errorTypeFor(status), "", overLimit(limit).Error()+" — "+requestBytesHint, "")
			return
		}
		id := "resp_" + newID()
		t.mu.Lock()
		t.ids = append(t.ids, id)
		t.mu.Unlock()
		resp := map[string]any{"id": id, "object": "response", "created_at": time.Now().Unix(), "status": "in_progress", "output": []any{}}
		if m := q["model"]; len(m) > 0 {
			resp["model"] = m
		}
		b, _ := json.Marshal(map[string]any{"type": "response.created", "response": resp})
		if rs.write(ctx, b) != nil {
			return
		}
		resp["status"] = "completed"
		resp["usage"] = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}
		b, _ = json.Marshal(map[string]any{"type": "response.completed", "response": resp})
		if rs.write(ctx, b) == nil {
			rs.keepWarmup(id, held, fresh, freshBytes, compact)
		}
		return
	}
	// the body the HTTP route would have had
	delete(q, "type")
	delete(q, "previous_response_id")
	delete(q, "generate")
	// WebSocket mode is always streamed; clients omit the HTTP stream field.
	q["stream"] = json.RawMessage("true")
	_, hasClientMetadata := q["client_metadata"]
	if rs.path == CodexPath+"/responses" && held.canonical() && held.prefix != nil && held.count() > 0 && socketTurnBody == nil {
		if plan, ok := buildTurnPlan(q, held, fresh, hasClientMetadata); ok {
			rs.sent += int64(plan.preStripLen)
			if socketTurnPlanObserver != nil {
				socketTurnPlanObserver(plan)
			}
			req, turnID := rs.requestPlan(ctx, plan)
			if req.Header.Get("X-Codex-Turn-State") == "" && turnID != "" && turnID == rs.stateTurn {
				req.Header.Set("X-Codex-Turn-State", rs.turnState)
			}
			out := &socketTurnWriter{rs: rs, ctx: ctx, run: t, h: http.Header{},
				codex: fromCodex(req.Header) || agentOf(req) == "codex", modelMetadata: req.URL.Path == CodexPath+"/responses"}
			rs.o.via.ServeHTTP(out, req)
			out.finish()
			if ctx.Err() != nil {
				if id := t.interrupted(); id != "" {
					rs.keepPlan(id, held, plan, interruptedCalls(out.items))
				}
				return
			}
			if !out.ended {
				t.cut = true
				return
			}
			if v := out.h.Get("X-Codex-Turn-State"); v != "" && turnID != "" {
				rs.stateTurn, rs.turnState = turnID, v
			}
			if out.id != "" && out.completed {
				rs.keepPlan(out.id, held, plan, out.items)
			}
			return
		}
	}
	built, err := buildTurnBody(q, held, fresh, true)
	if err != nil {
		rs.writeError(ctx, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error(), "")
		return
	}
	rs.sent += int64(len(built.body))
	if socketTurnBody != nil {
		socketTurnBody(built.body)
	}
	req, turnID := rs.request(ctx, built.body, hasClientMetadata)
	if hasClientMetadata {
		if buffered, ok := req.Body.(*socketRequestBody); ok {
			built.rebindBody(buffered.data)
		}
	}
	var witness *codexShapeWitness
	if rs.path == CodexPath+"/responses" && built.canonical && built.fallback == nil &&
		built.freshCount > 0 && (held.count() == 0 || held.prefix != nil) {
		witness = newCodexShapeWitness(built, held.count())
		if witness != nil {
			defer witness.clear()
			req = req.WithContext(withCodexShapeWitness(req.Context(), witness))
		}
	}

	if req.Header.Get("X-Codex-Turn-State") == "" && turnID != "" && turnID == rs.stateTurn {
		req.Header.Set("X-Codex-Turn-State", rs.turnState)
	}
	out := &socketTurnWriter{rs: rs, ctx: ctx, run: t, h: http.Header{},
		codex: fromCodex(req.Header) || agentOf(req) == "codex", modelMetadata: req.URL.Path == CodexPath+"/responses"}
	rs.o.via.ServeHTTP(out, req)
	out.finish()
	if ctx.Err() != nil {
		if id := t.interrupted(); id != "" {
			rs.keepBuilt(id, held, built, interruptedCalls(out.items))
		}
		return
	}
	if !out.ended {
		t.cut = true
		return
	}
	if v := out.h.Get("X-Codex-Turn-State"); v != "" && turnID != "" {
		rs.stateTurn, rs.turnState = turnID, v
	}
	if out.id != "" && out.completed {
		rs.keepBuiltWithWitness(out.id, held, built, out.items, witness)
	}
}

// socketTurnBody, set by the tests, is handed each body a turn is served
// with, to see that nothing keeps it once the turn is over.
var socketTurnBody func(body []byte)

// turnBody is json.Marshal(q) with input, as json.Marshal writes it, for
// q's input, written once into a slice of about its size. A turn wrote
// its conversation with json.Marshal twice, the list and then q around
// it, through encoding/json's scanner a byte at a time and a buffer that
// doubles and is copied out: about five copies of a long conversation on
// every turn, the garbage that sets the peak (marshalRaw has the rest).
func turnBody(q map[string]json.RawMessage, input []json.RawMessage) ([]byte, error) {
	body, _, err := turnBodyAfter(q, heldTurn{}, input)
	return body, err
}

type byteRange struct {
	start int
	end   int
}

// builtTurn is the POST body built for a socket turn together with the single
// contiguous byte range of canonical fresh items inside body. Slicing from the
// final body prevents retaining an earlier backing array across serveAgent if
// dst grows, and keeping one range avoids a per-item range table on first turns.
type builtTurn struct {
	body       []byte
	freshRange byteRange
	freshCount int
	fallback   []json.RawMessage
	freshBytes int
	canonical  bool
}

func (b builtTurn) capturedFreshRun() []byte {
	if !b.canonical || b.freshRange.end <= b.freshRange.start {
		return nil
	}
	return b.body[b.freshRange.start:b.freshRange.end:b.freshRange.end]
}

// rebindBody shifts freshRange onto the post-strip body created by
// withoutClientMetadata so the pre-strip body can be released before ServeHTTP.
// Canonical buildTurnBody sorts keys, so "client_metadata" always precedes
// "input" and every byte in freshRange shifts identically by len(post)-len(body).
func (b *builtTurn) rebindBody(post []byte) {
	if len(post) == 0 || len(b.body) == 0 || &post[0] == &b.body[0] {
		return
	}
	if b.canonical && b.freshRange.end > b.freshRange.start {
		delta := len(post) - len(b.body)
		start := b.freshRange.start + delta
		end := b.freshRange.end + delta
		if start < 0 || end > len(post) {
			return
		}
		b.freshRange = byteRange{start: start, end: end}
	}
	b.body = post
}

// turnBodyAfter sizes the held part from its previous encoding. It counts
// the new items' bytes as it writes them, excluding the list's punctuation.
func turnBodyAfter(q map[string]json.RawMessage, prior heldTurn, fresh []json.RawMessage) ([]byte, int, error) {
	built, err := buildTurnBody(q, prior, fresh, false)
	if err != nil {
		return nil, 0, err
	}
	return built.body, built.freshBytes, nil
}

func buildTurnBody(q map[string]json.RawMessage, prior heldTurn, fresh []json.RawMessage, captureFresh bool) (builtTurn, error) {
	q["input"] = nil
	priorCount := prior.count()
	n := 2 + prior.itemBytes + priorCount
	var keyBuf [16]string
	keys := keyBuf[:0]
	if len(q) > len(keyBuf) {
		keys = make([]string, 0, len(q))
	}
	for k, raw := range q {
		n += len(k) + escapedSize(raw) + 4
		keys = append(keys, k)
	}
	for _, raw := range fresh {
		n += escapedSize(raw) + 1
	}
	slices.Sort(keys)
	dst := make([]byte, 0, n)
	dst = append(dst, '{')
	ok := true
	var freshBytes int
	var freshRange byteRange
	for i, k := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		if dst, ok = appendJSONKey(dst, k, true); !ok {
			break
		}
		dst = append(dst, ':')
		if k != "input" {
			if dst, ok = appendRawJSON(dst, q[k], true, 1); !ok {
				break
			}
			continue
		}
		if priorCount == 0 && fresh == nil {
			dst = append(dst, "null"...)
			continue
		}
		dst = append(dst, '[')
		if prior.canonCount > 0 {
			dst = appendCanonicalItems(dst, prior.items[:prior.canonCount])
		}
		if prior.canonCount < len(prior.items) {
			if dst, ok = appendTurnItems(dst, prior.items[prior.canonCount:], prior.canonCount > 0); !ok {
				break
			}
		}
		if len(fresh) > 0 {
			if priorCount > 0 {
				dst = append(dst, ',')
			}
			start := len(dst)
			if dst, ok = appendTurnItems(dst, fresh, false); !ok {
				break
			}
			end := len(dst)
			freshBytes = end - start - (len(fresh) - 1)
			if captureFresh {
				freshRange = byteRange{start: start, end: end}
			}
		}
		dst = append(dst, ']')
	}
	if ok {
		var fallback []json.RawMessage
		if captureFresh && prior.canonCount < len(prior.items) && len(fresh) > 1 {
			fallback = fresh
		}
		return builtTurn{
			body:       append(dst, '}'),
			freshRange: freshRange,
			freshCount: len(fresh),
			fallback:   fallback,
			freshBytes: freshBytes,
			canonical:  true,
		}, nil
	}
	// a value encoding/json refuses: it says why
	if prior.canonCount > 0 {
		tailItems := fresh
		if prior.canonCount < len(prior.items) {
			tailItems = append(prior.items[prior.canonCount:len(prior.items):len(prior.items)], fresh...)
		}
		var tail []byte
		if len(tailItems) > 0 {
			var err error
			if tail, err = json.Marshal(tailItems); err != nil {
				return builtTurn{}, err
			}
			tail = tail[1 : len(tail)-1]
		}
		in := make([]byte, 0, 2+prior.itemBytes+priorCount+len(tail))
		in = append(in, '[')
		in = appendCanonicalItems(in, prior.items[:prior.canonCount])
		if len(tail) > 0 {
			in = append(in, ',')
			in = append(in, tail...)
		}
		in = append(in, ']')
		q["input"] = in
	} else {
		input := fresh
		if len(prior.items) != 0 {
			input = append(prior.items[:len(prior.items):len(prior.items)], fresh...)
		}
		in, err := json.Marshal(input)
		if err != nil {
			return builtTurn{}, err
		}
		q["input"] = in
	}
	body, err := json.Marshal(q)
	if err != nil {
		return builtTurn{}, err
	}
	return builtTurn{
		body:       body,
		freshCount: len(fresh),
		fallback:   fresh,
		freshBytes: compactTurnItemBytes(fresh),
	}, nil
}

func appendCanonicalItems(dst []byte, items []json.RawMessage) []byte {
	for i, item := range items {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, item...)
	}
	return dst
}

func appendTurnItems(dst []byte, items []json.RawMessage, after bool) ([]byte, bool) {
	for _, item := range items {
		if after {
			dst = append(dst, ',')
		}
		var ok bool
		if dst, ok = appendRawJSON(dst, item, true, 2); !ok {
			return dst, false
		}
		after = true
	}
	return dst, true
}

func compactTurnItemBytes(items []json.RawMessage) int {
	var size int
	for _, item := range items {
		if item == nil {
			size += len("null")
		} else {
			size += int(compactJSONSize(item))
		}
	}
	return size
}

// escapedSize is about what appendRawJSON writes of raw: its length, and
// the five bytes each <, > and & grows by as \u003c and the like. Code
// is full of them, and a slice that grows doubles.
func escapedSize(raw []byte) int {
	return len(raw) + 5*(bytes.Count(raw, []byte("<"))+bytes.Count(raw, []byte(">"))+bytes.Count(raw, []byte("&")))
}

// socketRequestBody marks a buffered turn received over a WebSocket.
type socketRequestBody struct{ bufferedRequestBody }

// request is the POST a turn stands for: the upgrade's own request, its
// URL, Host, address and headers, with the turn as its body.
func (rs *responsesSocket) request(ctx context.Context, body []byte, hasClientMetadata bool) (*http.Request, string) {
	o := rs.o.req
	req := o.Clone(ctx)
	req.Method = http.MethodPost
	req.Header = http.Header{}
	for k, vs := range o.Header {
		ck := http.CanonicalHeaderKey(k)
		if hopHeader(ck) || strings.HasPrefix(ck, "Sec-Websocket-") {
			continue
		}
		switch ck {
		case "Content-Type", "Content-Encoding", "Accept", "Accept-Encoding":
			continue
		case "Openai-Beta":
			// the socket's own beta (responses_websockets=…) isn't the turn's
			var keep []string
			for _, v := range vs {
				if !strings.Contains(v, "responses_websockets") {
					keep = append(keep, v)
				}
			}
			if len(keep) > 0 {
				req.Header[ck] = keep
			}
			continue
		}
		req.Header[ck] = append([]string(nil), vs...)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	// what Codex says in client_metadata here and in a header over HTTP
	// (codexSocketMessage, the other way)
	// — the turn state in the header alone, which goes on only to the
	// account that was given it (codex_turnstate.go)
	var turnID string
	if hasClientMetadata {
		turnID = gjson.GetBytes(body, "client_metadata.turn_id").String()
		if v := gjson.GetBytes(body, `client_metadata.x-codex-turn-state`).String(); v != "" {
			req.Header.Set("X-Codex-Turn-State", v)
			body = withoutClientMetadata(body, "x-codex-turn-state")
		}
		if strings.EqualFold(gjson.GetBytes(body, `client_metadata.ws_request_header_x_openai_internal_codex_responses_lite`).String(), "true") {
			req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
		}
	}
	req.Body = &socketRequestBody{newBufferedRequestBody(body)}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	req.RequestURI = ""
	return req, turnID
}

func (rs *responsesSocket) requestPlan(ctx context.Context, plan *socketTurnPlan) (*http.Request, string) {
	o := rs.o.req
	req := o.Clone(withSocketTurnPlan(ctx, plan))
	req.Method = http.MethodPost
	req.Header = http.Header{}
	for k, vs := range o.Header {
		ck := http.CanonicalHeaderKey(k)
		if hopHeader(ck) || strings.HasPrefix(ck, "Sec-Websocket-") {
			continue
		}
		switch ck {
		case "Content-Type", "Content-Encoding", "Accept", "Accept-Encoding":
			continue
		case "Openai-Beta":
			var keep []string
			for _, v := range vs {
				if !strings.Contains(v, "responses_websockets") {
					keep = append(keep, v)
				}
			}
			if len(keep) > 0 {
				req.Header[ck] = keep
			}
			continue
		}
		req.Header[ck] = append([]string(nil), vs...)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if plan.turnState != "" {
		req.Header.Set("X-Codex-Turn-State", plan.turnState)
	}
	if plan.responsesLite {
		req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "true")
	}
	req.Body = &socketPlanReader{plan: plan}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(plan.materialize())), nil }
	req.ContentLength = int64(plan.logicalLen)
	req.Header.Set("Content-Length", strconv.Itoa(plan.logicalLen))
	req.RequestURI = ""
	return req, plan.turnID
}

// socketTurnWriter takes the HTTP reply a turn is given and sends it on
// as the socket's frames: each event of a stream as one, an error as an
// error frame.
type socketTurnWriter struct {
	rs    *responsesSocket
	ctx   context.Context
	run   *socketTurnRun
	h     http.Header
	codex bool // the client is Codex's own: the backend's events are for it
	// modelMetadata says the turn is on the Codex backend's path, where a
	// client embedding Codex is given the model list's tag too (#7129).
	modelMetadata bool

	status int
	stream bool
	pw     *io.PipeWriter
	read   chan struct{}
	buf    bytes.Buffer // a reply that isn't a stream

	// what the reply said
	id               string
	items            []json.RawMessage
	ended, completed bool
	wroteErr         bool
}

func (w *socketTurnWriter) Header() http.Header { return w.h }

func (w *socketTurnWriter) WriteHeader(code int) {
	if w.status != 0 || code < 200 {
		return
	}
	w.status = code
	ct := w.h.Get("Content-Type")
	if code/100 == 2 && strings.Contains(ct, "event-stream") {
		w.startStream()
	}
}

func (w *socketTurnWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		if w.h.Get("Content-Type") == "" && (bytes.HasPrefix(b, []byte("event:")) || bytes.HasPrefix(b, []byte("data:"))) {
			w.h.Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(http.StatusOK)
	}
	if w.stream {
		return w.pw.Write(b)
	}
	if w.buf.Len() < socketErrMax || w.status/100 == 2 {
		w.buf.Write(b)
	}
	return len(b), nil
}

func (w *socketTurnWriter) Flush() {}

func (w *socketTurnWriter) startStream() {
	w.stream = true
	for _, f := range w.headerFrames() {
		w.send(f)
	}
	pr, pw := io.Pipe()
	w.pw, w.read = pw, make(chan struct{})
	go func() {
		defer close(w.read)
		err := readSocketSSE(pr, func(_, data string) error {
			data = strings.TrimSpace(data)
			if data == "" || data == "[DONE]" {
				return nil
			}
			return w.event([]byte(data))
		})
		pr.CloseWithError(err)
		if err == nil {
			io.Copy(io.Discard, pr)
		}
	}()
}

// headerFrames say what the HTTP route says in the reply's headers, as
// Codex reads it on a socket: the turn state and the model in
// response.metadata, the model list's tag in codex.response.metadata,
// and the account's windows in codex.rate_limits.
func (w *socketTurnWriter) headerFrames() [][]byte {
	// Codex's own events, which a typed client on the socket reads as
	// unknown variants and gives up on (as on the HTTP route, the same
	// guard in passthrough)
	if !w.codex && !w.modelMetadata {
		return nil
	}
	var out [][]byte
	meta := map[string]string{}
	if w.codex {
		for _, k := range []string{"x-codex-turn-state", "openai-model", "x-reasoning-included"} {
			if v := w.h.Get(k); v != "" {
				meta[k] = v
			}
		}
	}
	if len(meta) > 0 {
		b, _ := json.Marshal(map[string]any{"type": "response.metadata", "headers": meta})
		out = append(out, b)
	}
	if v := w.h.Get("X-Models-Etag"); v != "" {
		b, _ := json.Marshal(map[string]any{"type": "codex.response.metadata", "headers": map[string]string{"x-models-etag": v}})
		out = append(out, b)
	}
	if w.codex {
		if f := codexLimitsFrame(w.h); f != nil {
			out = append(out, f)
		}
	}
	return out
}

// codexLimitsFrame is the codex.rate_limits event the x-codex-* headers
// of a reply say (codexLimitHeaders, the other way), nil for none.
func codexLimitsFrame(h http.Header) []byte {
	windows := map[string]any{}
	for _, which := range []string{"primary", "secondary"} {
		used := h.Get("x-codex-" + which + "-used-percent")
		p, err := strconv.ParseFloat(used, 64)
		if err != nil {
			continue
		}
		w := map[string]any{"used_percent": p}
		if v, err := strconv.ParseInt(h.Get("x-codex-"+which+"-window-minutes"), 10, 64); err == nil {
			w["window_minutes"] = v
		}
		if v, err := strconv.ParseInt(h.Get("x-codex-"+which+"-reset-at"), 10, 64); err == nil {
			w["reset_at"] = v
		}
		windows[which] = w
	}
	if len(windows) == 0 {
		return nil
	}
	ev := map[string]any{"type": "codex.rate_limits", "rate_limits": windows}
	if p := h.Get("x-codex-plan-type"); p != "" {
		ev["plan_type"] = p
	}
	has, unl := h.Get("x-codex-credits-has-credits"), h.Get("x-codex-credits-unlimited")
	if has != "" && unl != "" {
		cr := map[string]any{"has_credits": strings.EqualFold(has, "true"), "unlimited": strings.EqualFold(unl, "true")}
		if b := h.Get("x-codex-credits-balance"); b != "" {
			cr["balance"] = b
		}
		ev["credits"] = cr
	}
	b, _ := json.Marshal(ev)
	return b
}

type socketResponseID string

func (id *socketResponseID) UnmarshalJSON(response []byte) error {
	*id = socketResponseID(gjson.GetBytes(response, "id").String())
	return nil
}

// event is one event of the reply's stream.
func (w *socketTurnWriter) event(data []byte) error {
	var e struct {
		Type     string           `json:"type"`
		Response socketResponseID `json:"response"`
		Item     json.RawMessage  `json:"item"`
	}
	if json.Unmarshal(data, &e) != nil {
		return nil // not JSON: Codex would skip it too
	}
	switch e.Type {
	case "response.created", "response.in_progress":
		w.note(string(e.Response))
	case "response.output_item.done":
		// Only a delivered item can be part of the client's next turn.
		if err := w.send(data); err != nil {
			return err
		}
		if len(e.Item) > 0 {
			if cap(e.Item)-len(e.Item) > len(e.Item) {
				e.Item = bytes.Clone(e.Item)
			}
			w.items = append(w.items, e.Item)
		}
		return nil
	case "response.completed":
		w.note(string(e.Response))
		w.ended, w.completed = true, true
	case "response.incomplete", "response.failed", "response.cancelled", "error":
		w.ended = true
	case "codex.response.metadata":
		// the model list's tag as magpie gives it (modelsEtag), which the
		// reply's header has
		if v := w.h.Get("X-Models-Etag"); v != "" && gjson.GetBytes(data, "headers.x-models-etag").Exists() {
			if b, ok := withModelsEtag(data, v); ok {
				data = b
			}
		}
	}
	return w.send(data)
}

func (w *socketTurnWriter) note(id string) {
	if id == "" {
		return
	}
	w.id = id
	w.run.mu.Lock()
	for _, have := range w.run.ids {
		if have == id {
			w.run.mu.Unlock()
			return
		}
	}
	w.run.ids = append(w.run.ids, id)
	w.run.mu.Unlock()
}

func (w *socketTurnWriter) send(frame []byte) error { return w.rs.write(w.ctx, frame) }

// finish is the end of the handler's reply.
func (w *socketTurnWriter) finish() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.stream {
		w.pw.Close()
		<-w.read
		return
	}
	if w.ctx.Err() != nil {
		return
	}
	if w.status/100 != 2 {
		w.sendHTTPError()
		return
	}
	// a whole reply: what its stream would have said
	body := bytes.TrimSpace(w.buf.Bytes())
	r := gjson.ParseBytes(body)
	if r.Get("object").String() != "response" || r.Get("id").String() == "" {
		w.status = http.StatusBadGateway
		w.buf.Reset()
		w.buf.WriteString(`{"error":{"type":"server_error","message":"the reply was neither a stream nor a response"}}`)
		w.sendHTTPError()
		return
	}
	for _, f := range w.headerFrames() {
		w.send(f)
	}
	w.event([]byte(`{"type":"response.created","response":` + string(body) + `}`))
	for i, it := range r.Get("output").Array() {
		ev, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "output_index": i, "item": json.RawMessage(it.Raw)})
		w.event(ev)
	}
	kind := "response.completed"
	switch r.Get("status").String() {
	case "incomplete":
		kind = "response.incomplete"
	case "failed":
		kind = "response.failed"
	}
	w.event([]byte(`{"type":"` + kind + `","response":` + string(body) + `}`))
}

// sendHTTPError is an error reply as Codex reads it on a socket: the
// status, the error object, retry instructions and any operation receipt.
func (w *socketTurnWriter) sendHTTPError() {
	w.ended = true
	body := bytes.TrimSpace(w.buf.Bytes())
	var e json.RawMessage
	if v := topGet(body, "error"); v.IsObject() {
		e = json.RawMessage(v.Raw)
	} else {
		msg := string(body)
		if !utf8.Valid(body) || msg == "" {
			msg = http.StatusText(w.status)
		}
		e, _ = json.Marshal(map[string]string{"type": "server_error", "message": msg})
	}
	headers := map[string]string{}
	for k := range w.h {
		lk := strings.ToLower(k)
		if lk == "x-should-retry" || lk == "x-magpie-operation" || lk == "x-magpie-extension" ||
			lk == "retry-after" || lk == "retry-after-ms" || strings.HasPrefix(lk, "x-codex-") ||
			strings.HasPrefix(lk, "x-ratelimit-") || lk == "x-request-id" || lk == "x-error-json" {
			headers[lk] = w.h.Get(k)
		}
	}
	frame := map[string]any{"type": "error", "status": w.status, "error": e}
	if len(headers) > 0 {
		frame["headers"] = headers
	}
	b, _ := json.Marshal(frame)
	w.send(b)
}

// withModelsEtag is a codex.response.metadata event with its
// x-models-etag set to v, every other member as it was.
func withModelsEtag(data []byte, v string) ([]byte, bool) {
	var top map[string]json.RawMessage
	var h map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil || json.Unmarshal(top["headers"], &h) != nil {
		return nil, false
	}
	h["x-models-etag"], _ = json.Marshal(v)
	top["headers"], _ = json.Marshal(h)
	b, err := json.Marshal(top)
	return b, err == nil
}
