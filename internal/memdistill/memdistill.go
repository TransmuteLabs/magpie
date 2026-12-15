// Package memdistill reads the agents' finished conversations and asks a
// model what in them is worth remembering: a preference the user stated,
// a rule learned from a correction, a fact of the project the code
// doesn't say. What it finds waits in memory as a candidate (To review)
// until the user keeps it or a second conversation proposes it again
// (memory.Save); nothing it proposes reaches an agent before. With Keep
// switched on, what it finds is in use at once.
//
// It runs when switched on (State.On), on sessions quiet for Quiet, each
// once for what it held when read: a session that goes on is read again
// later, whole. The hourly run reads at most PerRun; one the user asked
// for (ReadAll) reads every one due, and Stop ends it. The model is the one
// picked, else the caller's automatic choice. The request goes through
// magpie's own gateway (Complete), so masking and routing apply as to any
// agent's request.
package memdistill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/extension/builtin/memorydistillation"
	"github.com/yetone/magpie/internal/filelock"
	"github.com/yetone/magpie/internal/lastgood"
	"github.com/yetone/magpie/internal/memory"
	"github.com/yetone/magpie/internal/sessions"
	"github.com/yetone/magpie/internal/usage"
	sdk "github.com/yetone/magpie/pkg/extension"
)

var linkedDistillationCodec = memorydistillation.Codec()

// Complete sends one request to model, asked to reason at effort ("" the
// model's own default): a system text and one user message, and returns
// the reply's text.
type Complete = sdk.MemoryCompletion

const (
	// Quiet is how long a session has had no turn before it is read: one
	// still going is read when it stops
	Quiet = 30 * time.Minute
	// PerRun caps the sessions an hourly run sends to the model: more
	// than a busy hour brings, so only a backlog waits for the next run.
	// A run the user asked for (ReadAll) reads every one due
	// (RealZeroP27 on X: at 10 an hour, 400 took 40 hours)
	PerRun = 30
	// Back is how far back a run looks the first time it is switched on,
	// when no range is picked (State.Days 0)
	Back = 7 * 24 * time.Hour
	// All is State.Days for every conversation listed: the latest
	// Listed, read at once when picked (ReadAll), else PerRun an hour
	All = -1
	// Listed is how many of the latest sessions a run looks through
	Listed = 400
	// MinTurns is the fewest things the user said for a session to be read
	MinTurns = 2
	// MaxPerSession caps what one session may propose
	MaxPerSession = 5
	// budget is the transcript's size sent, in characters
	budget = 24_000
	// keepMarks is how long a read session's mark is kept
	keepMarks = 30 * 24 * time.Hour
)

// Agent is the agent id the model requests are made as (gateway.TokenFor),
// so Usage counts them apart, and whose sessions are never read.
const Agent = "memory"

// State is distill.json.
type State = sdk.MemoryDistillationState

// Cursor is where a session's last read ended: the parts numbered below
// N were sent (sessions.TranscriptAfter's numbering), and Sum is the
// parts' from N-sumMax (0 at least) to N-1 (partsSum), so a session
// written again from its start, or shorter, or with its last part the
// same and another before it, is read again whole. At is when it was
// set: one of a session never marked done that is no longer listed goes
// once it is older than keepMarks (runUpTo).
type Cursor = sdk.MemoryDistillationCursor

// sumMax is how many parts before a cursor its Sum covers.
const sumMax = 8

// partsSum is the fingerprint of the parts before a cursor: each's role,
// kind and text, each with its length, so no two lists run together.
func partsSum(ps []sessions.Part) string {
	h := sha256.New()
	for _, p := range ps {
		fmt.Fprintf(h, "%d:%s%d:%s%d:%s", len(p.Role), p.Role, len(p.Kind), p.Kind, len(p.Text), p.Text)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Path is distill.json; a variable for tests.
var Path = func() string { return appdir.Join(appdir.Config(), "distill.json") }

type runKind uint8

const (
	idleRun runKind = iota
	readRun
	dreamRun
)

var (
	now  = time.Now
	list = listed
	read = transcriptOf
	// readAfter reads s from the part after the first n (readFrom)
	readAfter = readFrom
	// running is held through a run in this process, and the file lock
	// across magpies
	running sync.Mutex
	// stopMu guards the active run and its cancellation.
	stopMu sync.Mutex
	active runKind
	stop   context.CancelFunc
	// doing and of are the run's progress: sessions gone through, of
	// how many
	doing, of atomic.Int64
)

func activeRun() (reading, dreaming bool, done, total int) {
	stopMu.Lock()
	defer stopMu.Unlock()
	return active == readRun, active == dreamRun, int(doing.Load()), int(of.Load())
}

// Stop ends the run going in this process, if any: the request in flight
// is dropped and its session read next time. It isn't an error.
func Stop() {
	stopMu.Lock()
	defer stopMu.Unlock()
	if stop != nil {
		stop()
	}
}

// ErrRunning is a run asked for while one is going.
var ErrRunning = errors.New("already reading conversations")

var errStopped = errors.New("conversation reading stopped")

// Load reads distill.json; a missing file is the default (off). One that
// can't be read is an error, never the default: a run doesn't start, and
// a change isn't written over it.
func Load() (State, error) {
	var s State
	b, err := lastgood.Read(Path(), lastgood.Into[State])
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	return s, nil
}

func save(s State) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	return lastgood.Keep(p, lastgood.Into[State], 0o600)
}

// change applies fn to distill.json under its lock.
func change(fn func(*State)) (State, error) {
	return changeState(fn, false)
}

func changeState(fn func(*State), stopAfter bool) (State, error) {
	unlock, held := filelock.Lock(Path()+".lock", 10*time.Second)
	if !held {
		return State{}, errors.New("distill.json is held by another magpie")
	}
	defer unlock()
	s, err := Load()
	if err != nil {
		return s, err
	}
	fn(&s)
	if err := save(s); err != nil {
		return s, err
	}
	if stopAfter {
		Stop()
	}
	return s, nil
}

// Ranges are the ranges, in days, reading can be set to look back: Back's
// seven first, All last.
var Ranges = []int{7, 30, 90, 365, All}

// since is the oldest a session read may be when days is picked at t.
func since(days int, t time.Time) time.Time {
	switch days {
	case All:
		return time.Time{}
	case 0:
		return t.Add(-Back).UTC()
	}
	return t.Add(-time.Duration(days) * 24 * time.Hour).UTC()
}

// Set switches distilling on or off and picks its model ("" automatic).
// Switched on from off, it looks back the range picked (Back by default)
// from now; switched off, the run going stops.
func Set(on bool, model string) (State, error) {
	state, _, err := Configure(SettingsChange{On: on, Model: model})
	return state, err
}

type SettingsChange = sdk.MemoryDistillationSettings

func Configure(in SettingsChange) (State, bool, error) {
	var effort string
	if in.Effort != nil {
		level, err := normalizedEffort(*in.Effort)
		if err != nil {
			return State{}, false, err
		}
		effort = level
	}
	var days int
	if in.Days != nil {
		rangeDays, err := normalizedRange(*in.Days)
		if err != nil {
			return State{}, false, err
		}
		days = rangeDays
	}
	model := strings.TrimSpace(in.Model)
	read := false
	state, err := changeState(func(s *State) {
		longer := false
		if in.Days != nil {
			lookback := since(days, now())
			longer = lookback.Before(s.Since)
			s.Days, s.Since = days, lookback
		} else if in.On && !s.On {
			s.Since = since(s.Days, now())
		}
		if in.Effort != nil {
			s.Effort = effort
		}
		if in.Keep != nil {
			s.Keep = *in.Keep
		}
		read = in.On && (!s.On || s.Model != model || longer)
		s.On, s.Model = in.On, model
	}, !in.On)
	return state, read && err == nil, err
}

// SetRange picks how far back reading looks: one of Ranges, from now. A
// conversation read already isn't read again for a longer range; one
// older than a shorter range isn't read.
func SetRange(days int) (State, error) {
	days, err := normalizedRange(days)
	if err != nil {
		return State{}, err
	}
	return change(func(s *State) {
		s.Days, s.Since = days, since(days, now())
	})
}

func normalizedRange(days int) (int, error) {
	if !slices.Contains(Ranges, days) {
		return 0, fmt.Errorf("a range of %v days, not %d", Ranges, days)
	}
	if days == 7 {
		days = 0 // Back, kept as before a range could be picked
	}
	return days, nil
}

// SetEffort picks the reasoning level the model is asked at, "" for its
// own default. A level the model doesn't have is fitted to the nearest it
// has when sent.
func SetEffort(effort string) (State, error) {
	effort, err := normalizedEffort(effort)
	if err != nil {
		return State{}, err
	}
	return change(func(s *State) { s.Effort = effort })
}

func normalizedEffort(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	if effort != "" && !slices.Contains(efforts, effort) {
		return "", fmt.Errorf("a reasoning level of %v, not %q", efforts, effort)
	}
	return effort, nil
}

// SetKeep sets the default for the next read without starting a run.
func SetKeep(on bool) (State, error) {
	return change(func(s *State) { s.Keep = on })
}

// efforts are the levels SetEffort takes (gateway's effortRank).
var efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// Result is what one run did.
type Result struct {
	Read  int
	Added int
}

// Run reads up to PerRun of the sessions due, if switched on, with auto
// when the state names no model. A model that fails stops the run: the
// sessions not read yet are read next time.
func Run(ctx context.Context, auto string, complete Complete) (Result, error) {
	return runUpTo(ctx, func() string { return auto }, complete, PerRun)
}

// ReadAll is Run over every session due, for a run the user asked for:
// switched on, a model or a longer range picked, Read now. Stop ends it.
func ReadAll(ctx context.Context, auto string, complete Complete) (Result, error) {
	return runUpTo(ctx, func() string { return auto }, complete, Listed)
}

func runUpTo(ctx context.Context, auto func() string, complete Complete, limit int) (Result, error) {
	read, err := prepareRead(ctx, auto, complete, limit)
	if err != nil {
		return Result{}, err
	}
	return read()
}

func startRun(ctx context.Context, kind runKind) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !running.TryLock() {
		return nil, nil, ErrRunning
	}
	unlock, held := filelock.Lock(Path()+".run", 0)
	if !held {
		running.Unlock()
		return nil, nil, ErrRunning
	}
	release := func() {
		unlock()
		running.Unlock()
	}
	stopMu.Lock()
	if err := ctx.Err(); err != nil {
		stopMu.Unlock()
		release()
		return nil, nil, err
	}
	active = kind
	ctx, cancel := context.WithCancelCause(ctx)
	if kind == readRun {
		stop = func() { cancel(errStopped) }
	}
	stopMu.Unlock()
	return ctx, func() {
		cancel(nil)
		stopMu.Lock()
		stop = nil
		doing.Store(0)
		of.Store(0)
		active = idleRun
		release()
		stopMu.Unlock()
	}, nil
}

func prepareRead(ctx context.Context, auto func() string, complete Complete, limit int) (func() (Result, error), error) {
	ctx, finish, err := startRun(ctx, readRun)
	if err != nil {
		return nil, err
	}
	return func() (Result, error) {
		defer finish()
		result, err := readUpTo(ctx, auto, complete, limit)
		if err == errStopped {
			err = nil
		}
		return result, err
	}, nil
}

func readUpTo(ctx context.Context, auto func() string, complete Complete, limit int) (Result, error) {
	if ctx.Err() != nil {
		return Result{}, context.Cause(ctx)
	}
	st, err := Load()
	if err != nil || !st.On {
		return Result{}, err
	}
	model := st.Model
	if model == "" && ctx.Err() == nil {
		model = auto()
	}
	if ctx.Err() != nil {
		return Result{}, context.Cause(ctx)
	}
	reread(&st)
	var res ran
	var runErr error
	if model == "" {
		runErr = errors.New("no model to read conversations with: pick one")
	} else {
		ss, oldest, keys, err := due(ctx, st, now())
		if ctx.Err() != nil {
			return Result{}, context.Cause(ctx)
		}
		if err != nil {
			return Result{}, err
		}
		res, runErr = run(ctx, ss, oldest, model, st.Effort, complete, limit, st)
		res.listed = keys
	}
	if context.Cause(ctx) == errStopped && errors.Is(runErr, context.Canceled) {
		runErr = nil
	}
	_, err = change(func(s *State) {
		s.Last, s.LastModel, s.Read, s.Added, s.Error, s.Left = now().UTC(), model, res.Read, res.Added, "", res.left
		s.Kept, s.Skipped = st.Keep, res.skipped
		if runErr != nil {
			s.Error = runErr.Error()
		}
		reread(s)
		if s.Done == nil {
			s.Done = map[string]time.Time{}
		}
		for k, at := range res.done {
			s.Done[k] = at
		}
		if len(res.cursors) > 0 && s.Cursors == nil {
			s.Cursors = map[string]Cursor{}
		}
		for k, c := range res.cursors {
			s.Cursors[k] = c
		}
		for k, at := range s.Done {
			if forget(at, res.oldest) {
				delete(s.Done, k)
				delete(s.Cursors, k)
			}
		}
		// a cursor of a session read in parts and never marked done: kept
		// while it is listed or younger than keepMarks
		for k, c := range s.Cursors {
			if _, done := s.Done[k]; !done && !res.listed[k] && !res.oldest.IsZero() && now().Sub(c.At) > keepMarks {
				delete(s.Cursors, k)
			}
		}
	})
	return res.Result, errors.Join(runErr, err)
}

type ran struct {
	Result
	done    map[string]time.Time
	cursors map[string]Cursor
	// skipped is what was left out as a rejected memory said again
	skipped int
	// oldest is the last turn of the oldest session listed, zero when
	// none was
	oldest time.Time
	// left is how many due weren't gone through
	left int
	// listed are the sessions listed, by key
	listed map[string]bool
}

// cursor sets k's cursor to c, from now.
func (r *ran) cursor(k string, c Cursor) {
	if r.cursors == nil {
		r.cursors = map[string]Cursor{}
	}
	c.At = now().UTC()
	r.cursors[k] = c
}

// listed are the latest Listed conversations as the Sessions page lists
// them: the agents' own files and the sessions only magpie's gateway
// recorded (WorkBuddy's, an agent's on another computer), each once
// (sessions.GatewayKeys). Reading only the files left every agent seen
// only through the gateway out of memory (bxgz233 on X: 1000+ WorkBuddy
// sessions, none read).
func listed(ctx context.Context) ([]sessions.Session, error) {
	native, err := sessions.ListContext(ctx, Listed)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, s := range native {
		for _, k := range sessions.GatewayKeys(s) {
			keys[k] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	external := usage.ListedGateway(keys, Listed)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	all := sessions.MergeExternal(native, external)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return all[:min(len(all), Listed)], nil
}

// transcriptOf reads s where it is kept: a gateway-only session from what
// the gateway recorded of it, any other from its agent's file.
func transcriptOf(ctx context.Context, s sessions.Session) (sessions.Transcript, error) {
	if s.Gateway {
		return sessions.GatewayTranscriptContext(ctx, s.Agent, s.ID)
	}
	return sessions.TranscriptOfContext(ctx, s)
}

// forget says a read session's mark, its last turn at, can go: it is
// older than keepMarks and than every session listed (oldest), so the
// session was deleted or fell off the listing, which it comes back to
// only with a turn after the mark. A mark kept only keepMarks would have
// a session older than that, inside the range, read again every hour.
// One older than the range picked is kept: switched off and on, or the
// range made shorter and then longer again, a session read before isn't
// read again.
func forget(at, oldest time.Time) bool {
	return now().Sub(at) > keepMarks && !oldest.IsZero() && at.Before(oldest)
}

// readFrom is s from the part after the first n, numbered as
// sessions.TranscriptAfter numbers them. A session magpie reads from a
// file of its agent's is read from there, and one the gateway recorded
// from what it recorded (sessions.GatewayTranscriptAfter), so a part past
// the first read's transcriptMax is reached too; one with no file (read
// whole by read) is read whole and its first n parts left out. Its Cut
// and Tail are left as read: what they mean is readOn's.
func readFrom(ctx context.Context, s sessions.Session, n int) (sessions.Transcript, error) {
	if n > 0 && s.Gateway {
		return sessions.GatewayTranscriptAfterContext(ctx, s.Agent, s.ID, n)
	}
	if n > 0 && s.Path != "" {
		return sessions.TranscriptAfterContext(ctx, s, n)
	}
	t, err := read(ctx, s)
	if err != nil {
		return t, err
	}
	if n <= 0 {
		return t, nil
	}
	n = min(n, len(t.Parts))
	t.Parts, t.From = t.Parts[n:], t.From+n
	return t, nil
}

// due are the sessions to read now, the latest first, and the last turn
// of the oldest listed.
func due(ctx context.Context, st State, t time.Time) ([]sessions.Session, time.Time, map[string]bool, error) {
	rows, err := list(ctx)
	if err != nil {
		return nil, time.Time{}, nil, err
	}
	keys := map[string]bool{}
	var out []sessions.Session
	var oldest time.Time
	for _, s := range rows {
		keys[key(s)] = true
		if err := ctx.Err(); err != nil {
			return nil, time.Time{}, nil, err
		}
		if oldest.IsZero() || s.Last.Before(oldest) {
			oldest = s.Last
		}
		switch {
		case s.Agent == Agent, !s.Transcript,
			s.ParentSession != "",
			t.Sub(s.Last) < Quiet, s.Last.Before(st.Since):
			continue
		}
		if at, ok := st.Done[key(s)]; ok && !s.Last.After(at) {
			continue
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b sessions.Session) int { return b.Last.Compare(a.Last) })
	if err := ctx.Err(); err != nil {
		return nil, time.Time{}, nil, err
	}
	return out, oldest, keys, nil
}

func key(s sessions.Session) string { return s.Agent + "/" + s.ID }

// reads is how sessions are read; each step names the agents read wrong
// before it, whose sessions are read again. 1: WorkBuddy's turns, each
// its context and the user's words in one block, were read as context
// whole, so every session had no turns and was marked done unread
// (bxgz233 on X).
const reads = 1

var rereadAgents = []string{"workbuddy", "workbuddy-ai", "codebuddy"}

// reread drops the Done marks a reading older than reads made of the
// agents it read wrong.
func reread(s *State) {
	if s.Reads >= reads {
		return
	}
	for k := range s.Done {
		agent, _, _ := strings.Cut(k, "/")
		if slices.Contains(rereadAgents, agent) {
			delete(s.Done, k)
			delete(s.Cursors, k)
		}
	}
	s.Reads = reads
}

// hops is how many parts of a long session with nothing the user said
// one run goes past without asking the model, before it leaves the rest
// for the next run.
const hops = 20

func run(ctx context.Context, ss []sessions.Session, oldest time.Time, model, effort string, complete Complete, limit int, st State) (ran, error) {
	r := ran{done: map[string]time.Time{}, oldest: oldest, left: len(ss)}
	of.Store(int64(len(ss)))
	var failed []error
	for _, s := range ss {
		if r.Read >= limit {
			break
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		r.left--
		doing.Add(1)
		k := key(s)
		c := st.Cursors[k]
		var sl slicedOf
		var text string
		var turns, used int
		var err error
		for hop := 0; ; hop++ {
			if sl, err = slice(ctx, s, c); err != nil {
				break
			}
			text, turns, used = upTo(sl.fresh)
			if used < len(sl.fresh) {
				sl.more = true // the rest didn't fit in what is sent
			}
			if turns > 0 || !sl.more || hop >= hops {
				break
			}
			// nothing the user said in this part of a longer session: on
			// past it, with no model asked
			c = sl.cursor(used)
		}
		if err != nil {
			if ctx.Err() != nil || interruptedTranscript(err) {
				r.left++
				return r, err
			}
			if unreadable(err) {
				// one with nothing magpie can read (gone, or a kind it
				// doesn't read) is tried again when it changes
				r.done[k] = s.Last
				continue
			}
			// a read that failed now (in use, no access, a half-written
			// file) says nothing of the session: neither its mark nor
			// its cursor moves, and the next run reads it again
			log.Printf("memdistill: %s: can't be read now, tried again next run: %v", k, err)
			continue
		}
		if turns == 0 || !sl.more && !sl.on && turns < MinTurns {
			// nothing the user said since the last read (a line of the
			// agent's own, a time stamp), or a short session: no model is
			// asked. With more to read, the cursor moves past what was
			// gone through and the rest is read next run, never marked
			// done. At the end it is done: the cursor where the last read
			// ended, or past the end when this run went on past parts
			switch {
			case sl.more:
				r.cursor(k, sl.cursor(used))
			case c != st.Cursors[k]:
				r.cursor(k, sl.cursor(used))
				r.done[k] = s.Last
			default:
				r.done[k] = s.Last
			}
			continue
		}
		proj := memory.ProjectOf(s.Cwd)
		// who said what is all keep needs of the transcript: taken now,
		// the parts (megabytes for a long session) aren't held through
		// the model call. Only what is sent: a quote from what was read
		// before, or what is left for the next run, is no ground for a
		// memory
		w := said(sessions.Transcript{Parts: sl.fresh[:used]})
		earlier := context1(sl.before)
		next, more := sl.cursor(used), sl.more
		sl = slicedOf{} // the parts aren't held through the model call
		codec := linkedDistillationCodec
		request := sdk.MemoryDistillationRequest{Earlier: earlier, Rejected: rejected(proj), Conversation: text, Known: known(proj)}
		if proj != nil {
			request.ProjectName = proj.Name
		}
		prompt := codec.DistillationPrompt(request)
		reply, err := complete(ctx, model, effort, prompt.System, prompt.User)
		if canceled := ctx.Err(); canceled != nil {
			r.left++
			return r, canceled
		}
		if err != nil {
			r.left++ // read again next time
			return r, fmt.Errorf("%s: %w", model, err)
		}
		r.Read++
		fs := codec.DistillationReply(reply)
		if fs == nil {
			err = errors.New("the answer holds no readable JSON array")
		}
		if err == nil {
			var added, skipped int
			added, skipped, err = keep(fs, s, proj, w, st.Keep)
			r.Added += added
			r.skipped += skipped
		}
		if err != nil {
			// an answer that can't be read, or what it found not saved:
			// neither the cursor nor the mark moves, and the part is sent
			// again next run
			failed = append(failed, fmt.Errorf("%s: %w", k, err))
			continue
		}
		r.cursor(k, next)
		if !more {
			r.done[k] = s.Last
		}
	}
	return r, errors.Join(failed...)
}

func interruptedTranscript(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var reply *sdk.Error
	return errors.As(err, &reply) && reply != nil && (reply.Code == "canceled" || reply.Code == "deadline")
}

// unreadable says a session's read failed for good, not for now: its
// file is gone, or it has no conversation magpie reads.
func unreadable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, sessions.ErrNoTranscript) || errors.Is(err, sessions.ErrNotRead)
}

// lead is how many parts before a cursor are read again, to check the
// parts it ends at (sumMax of them) and what was said just before
const lead = sumMax

// slicedOf is a session as one run reads it: what is new since its
// cursor (fresh, all of it with none), numbered from from, and, before
// that, the parts read already that were read again with it. more says
// the session goes on past what was read (readOn), so it is read on from
// its cursor next run rather than marked done.
type slicedOf struct {
	on            bool
	before, fresh []sessions.Part
	from          int
	more          bool
}

// cursor is where the cursor goes once the first used of fresh are sent.
func (sl slicedOf) cursor(used int) Cursor {
	all := append(slices.Clip(sl.before), sl.fresh[:used]...)
	return Cursor{N: sl.from + used, Sum: partsSum(all[max(0, len(all)-sumMax):])}
}

// slice reads s from its cursor c when the parts c ends at are still the
// ones they were; else, or with no cursor, whole.
func slice(ctx context.Context, s sessions.Session, c Cursor) (slicedOf, error) {
	if c.N > 0 {
		t, err := readAfter(ctx, s, max(0, c.N-lead))
		i0, i1 := max(0, c.N-sumMax)-t.From, c.N-t.From
		if err == nil && i0 >= 0 && i1 > i0 && i1 <= len(t.Parts) && partsSum(t.Parts[i0:i1]) == c.Sum {
			return slicedOf{on: true, before: t.Parts[:i1], fresh: t.Parts[i1:], from: c.N, more: readOn(s, t, i1)}, nil
		}
		// shorter, or written again: read whole
	}
	t, err := readAfter(ctx, s, 0)
	if err != nil {
		return slicedOf{}, err
	}
	return slicedOf{fresh: t.Parts, from: t.From, more: readOn(s, t, 0)}, nil
}

// readOn says t, read from s, stops before s's end, so a read from where
// it ends gives more: a file's read cut at its size (Cut), a gateway
// session's at transcriptMax (Tail). The gateway's Cut alone is not
// that: its first turns dropped past the 128 it keeps, a turn cut as it
// was recorded, or a last line half-written all read the same again.
// Nothing new read (at) is never more, or a session would be read on
// forever.
func readOn(s sessions.Session, t sessions.Transcript, at int) bool {
	if s.Gateway {
		return t.Tail && len(t.Parts) > at
	}
	return t.Cut && len(t.Parts) > at
}

// context1 is the last two turns of what was read before, user and
// assistant text alone, for the model to know what the new part follows.
func context1(before []sessions.Part) string {
	var lines []string
	users := 0
	for i := len(before) - 1; i >= 0 && users < 2; i-- {
		p := before[i]
		if p.Kind != "text" || p.Role != "user" && p.Role != "assistant" {
			continue
		}
		who := "Assistant"
		if p.Role == "user" {
			who, users = "User", users+1
			if p.By != "" {
				who = "Operator"
			}
		}
		lines = append(lines, who+": "+cut(p.Text, 600))
	}
	slices.Reverse(lines)
	return strings.Join(lines, "\n\n")
}

const (
	// rejectedMax and rejectedRunes cap what of the memories the user
	// threw away the model is shown: the newest, each whole
	rejectedMax   = 40
	rejectedRunes = 3000
	// dismissedSimThreshold is how alike (nearDismissed) a memory found
	// and one the user threw away are to be taken for the same
	dismissedSimThreshold = 0.6
	// simMin is the fewest letters and digits each needs for a likeness
	// to count; shorter ones are compared whole (memory.Save)
	simMin = 8
)

// rejected are the newest of the memories the user threw away that are
// everyone's or proj's (memory.DismissedFor), newest first, within
// rejectedRunes. Another project's are never shown to a model reading
// this one's conversation.
func rejected(proj *memory.Project) []string {
	ds, err := memory.DismissedFor(proj, rejectedMax)
	if err != nil {
		return nil
	}
	var out []string
	n := 0
	for i := len(ds) - 1; i >= 0; i-- {
		l := "- " + oneLine(ds[i])
		c := utf8.RuneCountInString(l) + 1
		if n+c > rejectedRunes {
			continue
		}
		n += c
		out = append(out, l)
	}
	return out
}

// bigrams are s's pairs of neighbouring runes.
func bigrams(s string) map[string]bool {
	r := []rune(s)
	out := make(map[string]bool, len(r))
	for i := 0; i+1 < len(r); i++ {
		out[string(r[i:i+2])] = true
	}
	return out
}

// alike is how much of a's and b's pairs of runes they share (Jaccard).
func alike(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	both := 0
	for k := range a {
		if b[k] {
			both++
		}
	}
	return float64(both) / float64(len(a)+len(b)-both)
}

// nearDismissed says text says again, in other words, one of the
// memories the user threw away (dismissed, as memory keeps them). Only
// those: one alike a memory waiting or in use is proposed as before,
// which is what confirms it (memory.Save, #8712). Alike in rune pairs is
// not enough: the two must also say no as often, name the same numbers
// and the same side of each pair of opposites (guard), so "doesn't upload
// to the cloud drive" is never the "uploads to the cloud drive" thrown
// away, nor port 9090 port 8080, nor English Chinese.
func nearDismissed(text string, dismissed []string) bool {
	t := bare(text)
	if utf8.RuneCountInString(t) < simMin {
		return false
	}
	tb, tg := bigrams(t), guard(text)
	for _, d := range dismissed {
		db := bare(d)
		if utf8.RuneCountInString(db) < simMin {
			continue
		}
		if alike(tb, bigrams(db)) >= dismissedSimThreshold && guard(d) == tg && sameOrder(text, d) {
			return true
		}
	}
	return false
}

// negWords are the English words that say no, and negZh the Chinese.
var (
	negWords = []string{"not", "no", "never", "none", "nothing", "nobody", "nowhere", "neither", "nor", "without", "cannot", "dont", "doesnt", "didnt", "wont", "isnt", "arent", "cant", "shouldnt"}
	negZh    = []string{"不", "没", "别", "勿", "未", "无", "非", "莫"}
)

// opposites are sets of words of which a text naming one says otherwise
// than one naming another; each set's words are its classes, each class
// words that say the same.
var opposites = [][][]string{
	{{"中文", "汉语", "chinese"}, {"英文", "英语", "english"}, {"日文", "日语", "japanese"}, {"韩文", "韩语", "korean"}},
	{{"简体"}, {"繁体"}},
	{{"开启", "打开", "启用", "允许", "enable", "enabled", "allow", "always"}, {"关闭", "禁用", "禁止", "disable", "disabled", "forbid", "never"}},
	{{"上传", "upload", "uploads"}, {"下载", "download", "downloads"}},
	{{"添加", "增加", "add"}, {"删除", "移除", "remove", "delete"}},
	{{"tabs", "tab", "制表符"}, {"spaces", "space", "空格"}},
	{{"前端", "frontend"}, {"后端", "backend"}},
	{{"浅色", "亮色", "light"}, {"深色", "暗色", "dark"}},
	{{"大写", "uppercase"}, {"小写", "lowercase"}},
	{{"windows"}, {"macos", "mac"}, {"linux"}},
	{{"true"}, {"false"}},
}

// guard is what of s two texts alike in their rune pairs must share to
// say the same (nearDismissed): how often it says no, its numbers in
// order, and the class of each set of opposites it names, in the order
// they first come: "允许上传禁止下载" is never "禁止上传允许下载".
func guard(s string) string {
	s = strings.ToLower(s)
	words := strings.FieldsFunc(strings.ReplaceAll(s, "’", "'"), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
	latin := latinWords(s)
	// at is where w first comes in s, -1 when it doesn't: an English
	// word as a whole word, a Chinese one anywhere
	at := func(w string) int {
		if w[0] >= utf8.RuneSelf {
			return strings.Index(s, w)
		}
		for _, l := range latin {
			if l.w == w {
				return l.at
			}
		}
		return -1
	}
	no := 0
	for _, w := range words {
		if strings.HasSuffix(w, "n't") || slices.Contains(negWords, strings.ReplaceAll(w, "'", "")) {
			no++
		}
	}
	for _, w := range negZh {
		no += strings.Count(s, w)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d", no)
	for _, n := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsDigit(r) }) {
		b.WriteString(" " + strings.TrimLeft(n, "0"))
	}
	type named struct{ at, set, class int }
	var found []named
	for i, set := range opposites {
		for j, class := range set {
			first := -1
			for _, w := range class {
				if n := at(w); n >= 0 && (first < 0 || n < first) {
					first = n
				}
			}
			if first >= 0 {
				found = append(found, named{first, i, j})
			}
		}
	}
	slices.SortStableFunc(found, func(a, b named) int { return a.at - b.at })
	for _, f := range found {
		fmt.Fprintf(&b, " %d.%d", f.set, f.class)
	}
	return b.String()
}

type latinWord struct {
	w  string
	at int
}

// latinWords are s's runs of ASCII letters and digits, in lower case,
// each with the byte it starts at.
func latinWords(s string) []latinWord {
	var out []latinWord
	start := -1
	for i := 0; i <= len(s); i++ {
		in := i < len(s) && ('a' <= s[i] && s[i] <= 'z' || 'A' <= s[i] && s[i] <= 'Z' || '0' <= s[i] && s[i] <= '9')
		if in && start < 0 {
			start = i
		}
		if !in && start >= 0 {
			out = append(out, latinWord{strings.ToLower(s[start:i]), start})
			start = -1
		}
	}
	return out
}

// sameOrder says the ASCII words each of a and b names once, and both
// name, come in the same order in both: "从D盘复制到E盘" is never
// "从E盘复制到D盘", nor "prefer tabs over spaces" "prefer spaces over
// tabs". A paraphrase that only reorders them is proposed again, which
// costs the user one more no; a reversal taken for the no would cost
// them the memory.
func sameOrder(a, b string) bool {
	once := func(s string) []string {
		ws := latinWords(s)
		n := map[string]int{}
		for _, w := range ws {
			n[w.w]++
		}
		var out []string
		for _, w := range ws {
			if n[w.w] == 1 {
				out = append(out, w.w)
			}
		}
		return out
	}
	wa, wb := once(a), once(b)
	shared := func(ws, other []string) []string {
		var out []string
		for _, w := range ws {
			if slices.Contains(other, w) {
				out = append(out, w)
			}
		}
		return out
	}
	return slices.Equal(shared(wa, wb), shared(wb, wa))
}

// upTo is what of parts is sent: user and assistant text alone (no tool
// calls, results or thinking), each turn named, in order until budget is
// full. used is how many parts it went through, every one when all fit;
// one turn alone longer than budget is cut to it, so used is never 0 for
// parts that aren't. A user turn a program wrote (sessions.Part.By) is
// the Operator's, never the User's (#9006). turns counts the user turns
// sent, either's.
func upTo(parts []sessions.Part) (text string, turns, used int) {
	var b strings.Builder
	for i, p := range parts {
		if p.Kind != "text" || p.Role != "user" && p.Role != "assistant" {
			used = i + 1
			continue
		}
		who, max := "User", 4000
		switch {
		case p.Role == "assistant":
			who, max = "Assistant", 1200
		case p.By != "":
			who = "Operator"
		}
		line := who + ": " + cut(p.Text, max)
		if b.Len() > 0 {
			line = "\n\n" + line
		}
		if b.Len()+len(line) > budget {
			if b.Len() > 0 {
				return b.String(), turns, used
			}
			line = cutBytes(line[:budget])
		}
		b.WriteString(line)
		if p.Role == "user" {
			turns++
		}
		used = i + 1
	}
	return b.String(), turns, len(parts)
}

func cut(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

func cutBytes(s string) string { return strings.ToValidUTF8(s, "") }

// known are the memories the model is shown, so it proposes none of them
// again: the ones in use everyone has, and the project's. The ones waiting
// To review aren't shown: one proposed again from another conversation is
// what confirms it (memory.Save, #8712), and shown, it never was.
func known(proj *memory.Project) []string {
	ms, _, err := memory.Owner().All()
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range ms {
		if m.Status != memory.Active {
			continue
		}
		if m.Scope == memory.Global || proj != nil && m.Scope == "project:"+proj.Key {
			out = append(out, m.Text)
		}
	}
	if len(out) > 80 {
		out = out[len(out)-80:]
	}
	return out
}

// words keeps normalized quote evidence by turn and its original speaker.
// User evidence wins if both a user and a program said the same words.
type words struct {
	user, program []spokenWords
}

type spokenWords struct {
	text, by string
}

func said(t sessions.Transcript) words {
	var w words
	for _, p := range t.Parts {
		if p.Kind != "text" || p.Role != "user" {
			continue
		}
		text := bare(p.Text)
		if text == "" {
			continue
		}
		turn := spokenWords{text: text, by: p.By}
		if p.By == "" {
			w.user = append(w.user, turn)
		} else {
			w.program = append(w.program, turn)
		}
	}
	return w
}

// whose is who wrote quote q (bare), "" the user; ok is false when no
// one in the session did. The user's words win where both wrote them.
func (w words) whose(q string) (by string, ok bool) {
	if q == "" {
		return "", false
	}
	for _, turns := range [][]spokenWords{w.user, w.program} {
		for _, turn := range turns {
			if strings.Contains(turn.text, q) {
				return turn.by, true
			}
		}
	}
	return "", false
}

// programKinds are what a program's words may give: what was learned or
// decided about the project. Who the user is, what they prefer and the
// rules they set come from the user alone (#9006).
var programKinds = []string{memory.Fact, memory.Reference, memory.Procedure, memory.Episode}

// bare is s lower-cased with everything but letters and digits taken out.
func bare(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// keep saves what was found as candidates, or in use at once with active
// (State.Keep), each from s, and counts the new ones. Each rests on words
// written in a user turn (their, as bare gives them): one without is the
// assistant's own instructions or notes said back, or made up, and is
// dropped. A kind not known is a fact; a project scope
// without a project is everyone's, and a scope not said is the kind's
// (memory.DefaultScope).
//
// One whose words a program wrote, not the user (#9006), is one of
// programKinds or dropped, and its project's whatever the model said, or
// dropped without one: a program's prompt is never the user's profile or
// rule, nor everyone's. It says what wrote it (Source.By), and memory
// tags it Automated while a program wrote every source of it.
//
// One that says again, in other words, what the user threw away before
// (nearDismissed) isn't saved either, and is counted in skipped.
//
// err is a save that failed, or the memories thrown away not read: not
// one memory.Save turned away as no memory (memory.IsInvalid), which is
// left out as the model's own mistake.
func keep(fs []sdk.MemoryDistillationProposal, s sessions.Session, proj *memory.Project, their words, active bool) (n, skipped int, err error) {
	var dismissed []string
	loaded := false
	for i, f := range fs {
		if i >= MaxPerSession {
			break
		}
		text := strings.TrimSpace(f.Text)
		if text == "" || utf8.RuneCountInString(text) > 400 {
			continue
		}
		by, ok := their.whose(bare(f.Quote))
		if !ok {
			continue
		}
		if !loaded {
			loaded = true
			if dismissed, err = memory.Dismissed(0); err != nil {
				return n, skipped, err
			}
		}
		if nearDismissed(text, dismissed) {
			skipped++
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(f.Kind))
		if !slices.Contains(memory.Kinds, kind) {
			kind = memory.Fact
		}
		if by != "" {
			if !slices.Contains(programKinds, kind) || proj == nil {
				continue
			}
			f.Scope = "project"
		}
		scope, p := memory.Global, (*memory.Project)(nil)
		switch strings.ToLower(strings.TrimSpace(f.Scope)) {
		case "global":
		case "project":
			if proj != nil {
				scope = "project:" + proj.Key
			}
		default:
			// none said: by kind, as memory_save keeps it
			scope = memory.DefaultScope(kind, proj)
		}
		if scope != memory.Global {
			p = proj
		}
		why, status := cut(strings.TrimSpace(f.Why), 300), memory.Candidate
		if active {
			status = memory.Active
		}
		src := &memory.Source{Agent: s.Agent, Session: s.ID, Dir: s.Cwd, Quote: cut(strings.TrimSpace(f.Quote), 300), By: by}
		if proj != nil {
			src.Project = proj.Key
		}
		_, added, err := memory.Owner().Save(memory.Input{Text: &text, Kind: &kind, Scope: &scope, Why: &why, Status: &status}, memory.FromInferred, src, p)
		switch {
		case err != nil && !memory.IsInvalid(err):
			return n, skipped, err
		case err == nil && added:
			n++
		}
	}
	return n, skipped, nil
}

// Keep runs Run first after first, then every interval, until ctx ends,
// and Dream after it when one is due (Dreams); auto gives the automatic
// model at each run. Each tick applies memory's retention first
// (memory.Prune), distilling on or off. serves, when not nil, says
// whether complete can be sent anything now: a magpie beside the one
// serving the gateway leaves the reading and the tidy to that one, which
// runs Keep too, rather than writing its own failure into distill.json
// every hour (#7399).
func Keep(ctx context.Context, first, interval time.Duration, auto func() string, complete Complete, serves func() bool) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		t.Reset(interval)
		// retention holds whether distilling is on or not: memories saved
		// by agents leave candidates and archived ones too
		if _, err := memory.Owner().Prune(); err != nil {
			log.Println("memory: retention:", err)
		}
		if serves != nil && !serves() {
			continue
		}
		// once, distilling on or off: what was found before is marked
		// for the user to look over (mark.go)
		if st, err := Load(); err == nil && st.Marked < marks {
			if n, err := Mark(ctx); err != nil {
				log.Println("memory: marking what programs wrote:", err)
			} else if n > 0 {
				log.Printf("memory: %d memories found in what a program wrote, tagged %q", n, memory.Automated)
			}
		}
		// switched off (the default): nothing to read, nor a model to
		// ask. auto picks one from every provider's models, and that
		// loaded the whole catalog (3.6 MB) for a run that read nothing
		if st, err := Load(); err == nil && !st.On {
			continue
		}
		if _, err := runUpTo(ctx, auto, complete, PerRun); err != nil && !errors.Is(err, ErrRunning) {
			log.Println("memory: reading conversations:", err) // and in the Memory tab
		}
		if st, err := Load(); err == nil && Dreams(st, now()) {
			if _, err := runDream(ctx, auto, complete); err != nil && !errors.Is(err, ErrRunning) {
				log.Println("memory: tidying:", err)
			}
		}
	}
}

// asksCap is how many requests a tidy makes at most.
func asksCap(s State) int {
	if s.SweepChunks > 0 {
		return s.SweepChunks
	}
	return nightAsks
}
