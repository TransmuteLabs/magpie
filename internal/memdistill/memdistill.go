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
		ss, oldest, err := due(ctx, st, now())
		if ctx.Err() != nil {
			return Result{}, context.Cause(ctx)
		}
		if err != nil {
			return Result{}, err
		}
		res, runErr = run(ctx, ss, oldest, model, st.Effort, complete, limit, st.Keep)
	}
	if context.Cause(ctx) == errStopped && errors.Is(runErr, context.Canceled) {
		runErr = nil
	}
	_, err = change(func(s *State) {
		s.Last, s.LastModel, s.Read, s.Added, s.Error, s.Left = now().UTC(), model, res.Read, res.Added, "", res.left
		s.Kept = st.Keep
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
		for k, at := range s.Done {
			if forget(at, s.Since, res.oldest) {
				delete(s.Done, k)
			}
		}
	})
	return res.Result, errors.Join(runErr, err)
}

type ran struct {
	Result
	done map[string]time.Time
	// oldest is the last turn of the oldest session listed, zero when
	// none was
	oldest time.Time
	// left is how many due weren't gone through
	left int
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

// forget says a read session's mark, its last turn at, can go: the
// session is older than since, so it is never read again, or older than
// keepMarks and than every session listed (oldest), so it was deleted or
// fell off the listing, which it comes back to only with a turn after
// the mark. A mark kept only keepMarks would have a session older than
// that, inside the range, read again every hour.
func forget(at, since, oldest time.Time) bool {
	return at.Before(since) || now().Sub(at) > keepMarks && !oldest.IsZero() && at.Before(oldest)
}

// due are the sessions to read now, the latest first, and the last turn
// of the oldest listed.
func due(ctx context.Context, st State, t time.Time) ([]sessions.Session, time.Time, error) {
	rows, err := list(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	var out []sessions.Session
	var oldest time.Time
	for _, s := range rows {
		if err := ctx.Err(); err != nil {
			return nil, time.Time{}, err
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
		return nil, time.Time{}, err
	}
	return out, oldest, nil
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
		}
	}
	s.Reads = reads
}

func run(ctx context.Context, ss []sessions.Session, oldest time.Time, model, effort string, complete Complete, limit int, active bool) (ran, error) {
	r := ran{done: map[string]time.Time{}, oldest: oldest, left: len(ss)}
	of.Store(int64(len(ss)))
	for _, s := range ss {
		if r.Read >= limit {
			break
		}
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		r.left--
		doing.Add(1)
		tr, err := read(ctx, s)
		if canceled := ctx.Err(); canceled != nil {
			r.left++
			return r, canceled
		}
		if err != nil {
			if interruptedTranscript(err) {
				r.left++
				return r, err
			}
			// one that can't be read now is tried again when it changes
			r.done[key(s)] = s.Last
			continue
		}
		text, turns := transcript(tr)
		if turns < MinTurns {
			r.done[key(s)] = s.Last
			continue
		}
		proj := memory.ProjectOf(s.Cwd)
		// who said what is all keep needs of the transcript: taken now,
		// the parts (megabytes for a long session) aren't held through
		// the model call
		w := said(tr)
		codec := linkedDistillationCodec
		request := sdk.MemoryDistillationRequest{Conversation: text, Known: known(proj)}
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
		r.done[key(s)] = s.Last
		r.Added += keep(codec.DistillationReply(reply), s, proj, w, active)
	}
	return r, nil
}

func interruptedTranscript(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var reply *sdk.Error
	return errors.As(err, &reply) && reply != nil && (reply.Code == "canceled" || reply.Code == "deadline")
}

// transcript is what was said, user and assistant text alone (no tool
// calls, results or thinking), each turn named, within budget: the start
// and the end kept when it is longer. A user turn a program wrote
// (sessions.Part.By) is the Operator's, never the User's (#9006). turns
// counts the user turns, either's.
func transcript(t sessions.Transcript) (string, int) {
	var lines []string
	turns := 0
	for _, p := range t.Parts {
		if p.Kind != "text" || p.Role != "user" && p.Role != "assistant" {
			continue
		}
		who, max := "User", 4000
		switch {
		case p.Role == "assistant":
			who, max = "Assistant", 1200
		case p.By != "":
			who = "Operator"
			turns++
		default:
			turns++
		}
		lines = append(lines, who+": "+cut(p.Text, max))
	}
	s := strings.Join(lines, "\n\n")
	if len(s) > budget {
		head, tail := budget/3, budget-budget/3
		s = cutBytes(s[:head]) + "\n\n[…]\n\n" + strings.ToValidUTF8(s[len(s)-tail:], "")
	}
	return s, turns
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

// keep counts the new proposals saved from s. With Keep enabled they
// are active, otherwise candidates. Each quote must occur within a single turn.
// Program evidence is limited to facts, references, procedures and episodes
// scoped to the session's project. A kind not known is a fact; a project scope
// without a project is everyone's, and a scope not said is the kind's
// (memory.DefaultScope).
func keep(fs []sdk.MemoryDistillationProposal, s sessions.Session, proj *memory.Project, their words, active bool) int {
	n := 0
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
		if err == nil && added {
			n++
		}
	}
	return n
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
