// Package memory is what the agents know from earlier conversations, kept
// once for all of them: a preference the user stated in Claude Code is
// known to Codex the next day. Each memory is one short fact with where it
// holds (everywhere, a project, an agent), what kind of fact it is, the
// user's tags, and where it came from. The agents read and add to it
// through the memory MCP server (gateway/memory_mcp.go), and the ones the
// user picks are also given a digest of it in their instructions
// (library/instructions.go). The Library's Memory tab lists and edits it.
//
// It is a folder of Markdown files in magpie's config folder, one a memory
// (store.go): one writer at a time across magpies (filelock), a change to
// several written all or none (a journal), and a file that can't be read
// is unknown, never empty, so nothing is written over it.
package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// The kinds of memory. A kind decides how long a memory stays true and
// where it goes in a digest, so it is a field of its own, not a tag.
const (
	Profile    = "profile"    // who the user is: role, languages, what they know
	Preference = "preference" // how the user wants things done
	Rule       = "rule"       // a rule learned from a correction, with why
	Fact       = "fact"       // something true of a project the code doesn't say
	Reference  = "reference"  // where something is: a host, a dashboard, a URL
	Procedure  = "procedure"  // how something is done: steps that worked
	Episode    = "episode"    // what happened or was decided, and when
)

// Kinds are the kinds in the order a digest gives them.
var Kinds = []string{Profile, Preference, Rule, Reference, Fact, Procedure, Episode}

// Where a memory came from.
const (
	FromUser     = "user"     // typed or edited by the user
	FromAgent    = "agent"    // saved by an agent through the MCP server
	FromImported = "imported" // read from an agent's own memory files
	FromInferred = "inferred" // distilled from a conversation
)

// A memory's state.
const (
	Active     = "active"
	Candidate  = "candidate"  // waiting for the user to keep or drop it
	Archived   = "archived"   // set aside: out of searches and digests, kept
	Superseded = "superseded" // replaced by SupersededBy
)

// Global is the scope of a memory that holds everywhere. A project's is
// "project:" and its key (ProjectOf), an agent's "agent:" and its id.
const Global = "global"

// GlobalKinds are the kinds a new memory with no scope given holds
// everywhere: who the user is and how they want things. The others hold
// in the project they were saved in. memory_save, memdistill and the
// Memory tab's Add (from /api/memory) all default this way (#8188).
var GlobalKinds = []string{Profile, Preference, Rule}

// DefaultScope is where a new memory of kind goes when no scope is given:
// everywhere for GlobalKinds, else p's scope. With no project it holds
// everywhere.
func DefaultScope(kind string, p *Project) string {
	if s := ScopeOf(p); s != "" && !slices.Contains(GlobalKinds, kind) {
		return s
	}
	return Global
}

// MaxText is the longest a memory's text may be: one fact, not a document.
const MaxText = 2000

type Memory = sdk.MemoryRecord
type Source = sdk.MemorySource
type Project = sdk.MemoryProject
type Input = sdk.MemoryInput

// Automated is the tag of a memory found in what a program wrote, not the
// user (Source.By), so the Memory tab's search finds every one (#9006).
const Automated = "automated"

// Driven says every source of m that says who wrote it was a program:
// one the user said too, or with no source, isn't.
func Driven(m *Memory) bool {
	if len(m.Sources) == 0 {
		return false
	}
	for _, s := range m.Sources {
		if s.By == "" {
			return false
		}
	}
	return true
}

// file is all of memory as read from Dir (store.go).
type file struct {
	Version  int                 `json:"version"`
	Memories []*Memory           `json:"memories"`
	Projects map[string]*Project `json:"projects,omitempty"`
	// Digest is the text each scope's digest had when it was last
	// published (Publish): what the agents' instructions are given, which
	// changes only when the user changes memory or once a day, so an
	// agent's save doesn't rewrite every agent's instructions mid-session
	Digest map[string]string `json:"digest,omitempty"`
	// DigestFor is, for an agent with memories of its own, every part of
	// its digest as published: its own memories take room the others
	// had (fit), so its parts differ from Digest's
	DigestFor   map[string]map[string]string `json:"digestFor,omitempty"`
	DigestNoWhy bool                         `json:"digestNoWhy,omitempty"`
	Published   time.Time                    `json:"published,omitzero"`
	// Dismissed are the texts (norm) of memories distilled from
	// conversations that the user deleted or archived, the last
	// maxDismissed: never proposed again
	Dismissed []string `json:"dismissed,omitempty"`
	// DismissedScoped is Dismissed by the scope each was in (global,
	// project:<key>, agent:<id>), the last maxDismissedScoped of each: what
	// is shown to a model reading one project's conversation is that
	// project's and everyone's alone (DismissedFor). A text thrown away
	// before it was kept has no scope here, and is in Dismissed alone
	DismissedScoped map[string][]string `json:"dismissedScoped,omitempty"`
	// Removed is when each memory deleted for good was deleted, kept
	// keepRemoved: a sync doesn't bring it back from a computer that
	// still has it (Combine)
	Removed map[string]time.Time `json:"removed,omitempty"`
	// Declined are the suggestions the user turned down (Suggest), by
	// key, the last maxDeclined
	Declined []string `json:"declined,omitempty"`

	// what read found on disk, for write to change only what changed
	// (store.go): each memory file's hash as read, the ids whose file
	// can't be read (never written over nor removed), the hashes magpie
	// last wrote (written: another is the user's edit), and meta.json's
	// bytes
	seen    map[string]string
	broken  map[string]bool
	written map[string]string
	metaB   []byte
	// counts are what this change does, counted once it is written
	// (stats.go)
	counts *Day
	// wordIdx caches tokenized postings and norm(Text) for a cached snapshot.
	wordIdx *wordIndex
}

// maxDismissed is how many dismissed texts are kept, and
// maxDismissedScoped how many of each scope's.
const (
	maxDismissed       = 1000
	maxDismissedScoped = 200
)

// dismiss notes that the user threw m away, when it was distilled: the
// same text isn't proposed again.
func dismiss(f *file, m *Memory) {
	if m.Origin != FromInferred {
		return
	}
	n := norm(m.Text)
	if sc := f.DismissedScoped[m.Scope]; m.Scope != "" && !slices.Contains(sc, n) {
		if f.DismissedScoped == nil {
			f.DismissedScoped = map[string][]string{}
		}
		sc = append(sc, n)
		if len(sc) > maxDismissedScoped {
			sc = sc[len(sc)-maxDismissedScoped:]
		}
		f.DismissedScoped[m.Scope] = sc
	}
	if slices.Contains(f.Dismissed, n) {
		return
	}
	f.Dismissed = append(f.Dismissed, n)
	if len(f.Dismissed) > maxDismissed {
		f.Dismissed = f.Dismissed[len(f.Dismissed)-maxDismissed:]
	}
}

// DismissedFor is the newest n texts (norm) of distilled memories the user
// threw away that are everyone's (global) or proj's (nil for none), oldest
// of them first, newest last; every one when n <= 0. Another project's are
// never among them: they are shown to a model reading proj's conversation
// (memdistill), and one project's notes aren't another's to see. Those
// thrown away with no scope kept (Dismissed alone) aren't either.
func DismissedFor(proj *Project, n int) ([]string, error) {
	f, err := viewShared()
	if err != nil {
		return nil, err
	}
	g := f.DismissedScoped[Global]
	var pr []string
	if proj != nil && proj.Key != "" {
		pr = f.DismissedScoped["project:"+proj.Key]
	}
	// newest first, the two taken in turn
	var out []string
	for i, j := len(g)-1, len(pr)-1; i >= 0 || j >= 0; {
		if n > 0 && len(out) >= n {
			break
		}
		if j >= 0 && (i < 0 || len(out)%2 == 0) {
			if !slices.Contains(out, pr[j]) {
				out = append(out, pr[j])
			}
			j--
			continue
		}
		if !slices.Contains(out, g[i]) {
			out = append(out, g[i])
		}
		i--
	}
	slices.Reverse(out)
	return out, nil
}

// Dismissed is the last n texts (norm) of distilled memories the user
// deleted or archived, every one kept when n <= 0 or n is more than
// there are. They are in the order they were thrown away, oldest first:
// the newest is the last.
func Dismissed(n int) ([]string, error) {
	f, err := viewShared()
	if err != nil {
		return nil, err
	}
	d := f.Dismissed
	if n > 0 && n < len(d) {
		d = d[len(d)-n:]
	}
	return slices.Clone(d), nil
}

// now is the clock; a variable for tests
var now = time.Now

// ErrNotFound is a memory id that isn't there.
var ErrNotFound = errors.New("no memory with that id")

// All is every memory, in every state, newest change first, and the
// projects they are kept for.
func All() ([]*Memory, map[string]*Project, error) {
	f, err := view()
	if err != nil {
		return nil, nil, err
	}
	slices.SortStableFunc(f.Memories, func(a, b *Memory) int { return b.Updated.Compare(a.Updated) })
	if f.Projects == nil {
		f.Projects = map[string]*Project{}
	}
	return f.Memories, f.Projects, nil
}

// TabView is one snapshot of the Memory tab's store state, computed under a
// single read so memories, digest settings and suggestions agree.
type TabView struct {
	Memories      []*Memory
	Projects      map[string]*Project
	DigestOmitWhy bool
	Suggestions   []Suggestion
	Stats         *Report
}

// ReadTabView reads the Memory store once for the GUI tab response:
// suggestions are derived before memories are sorted newest-change first,
// matching Suggest and All on the same snapshot. A positive statsDays
// includes activity from those same records when the counts can be read.
func ReadTabView(statsDays int) (*TabView, error) {
	f, err := view()
	if err != nil {
		return nil, err
	}
	suggestions := suggestFrom(f)
	var stats *Report
	if statsDays > 0 {
		stats, _ = statsFrom(f.Memories, statsDays)
	}
	slices.SortStableFunc(f.Memories, func(a, b *Memory) int { return b.Updated.Compare(a.Updated) })
	if f.Projects == nil {
		f.Projects = map[string]*Project{}
	}
	return &TabView{
		Memories:      f.Memories,
		Projects:      f.Projects,
		DigestOmitWhy: f.DigestNoWhy,
		Suggestions:   suggestions,
		Stats:         stats,
	}, nil
}

// Get is the memory with id.
func Get(id string) (*Memory, error) {
	f, err := view()
	if err != nil {
		return nil, err
	}
	if m := find(f, id); m != nil {
		return m, nil
	}
	return nil, ErrNotFound
}

func find(f *file, id string) *Memory {
	for _, m := range f.Memories {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "m_" + hex.EncodeToString(b)
}

// Check says what is wrong with a memory's fields, nil when nothing.
// invalid is an error check gives: the memory itself isn't one that can
// be kept, not that memory can't be written (IsInvalid).
type invalid struct{ error }

func (e invalid) Unwrap() error { return e.error }

// IsInvalid says err is a memory Save turned away as not one that can be
// kept (check), not one memory failed to write.
func IsInvalid(err error) bool {
	var e invalid
	return errors.As(err, &e)
}

func check(m *Memory) error {
	if err := checked(m); err != nil {
		return invalid{err}
	}
	return nil
}

func checked(m *Memory) error {
	switch {
	case strings.TrimSpace(m.Text) == "":
		return errors.New("a memory needs its text")
	case utf8.RuneCountInString(m.Text) > MaxText:
		return fmt.Errorf("a memory is one fact, up to %d characters: this one has %d", MaxText, utf8.RuneCountInString(m.Text))
	case !slices.Contains(Kinds, m.Kind):
		return fmt.Errorf("kind %q isn't one of %s", m.Kind, strings.Join(Kinds, ", "))
	case !validScope(m.Scope):
		return fmt.Errorf("scope %q isn't %q, project:<key> or agent:<id>", m.Scope, Global)
	case !slices.Contains([]string{Active, Candidate, Archived, Superseded}, m.Status):
		return fmt.Errorf("status %q isn't active, candidate, archived or superseded", m.Status)
	}
	return nil
}

func validScope(s string) bool {
	if s == Global {
		return true
	}
	for _, p := range []string{"project:", "agent:"} {
		if rest, ok := strings.CutPrefix(s, p); ok && strings.TrimSpace(rest) != "" && !strings.ContainsAny(rest, "\n\r") {
			return true
		}
	}
	return false
}

// CleanTags are tags as kept: trimmed, lower case, no "#", each once, in
// the order given.
func CleanTags(tags []string) []string {
	out := []string{}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "#")))
		t = strings.Join(strings.Fields(t), "-")
		if t != "" && utf8.RuneCountInString(t) <= 40 && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func apply(m *Memory, in Input) {
	if in.Text != nil {
		m.Text = strings.TrimSpace(*in.Text)
	}
	if in.Kind != nil {
		m.Kind = strings.ToLower(strings.TrimSpace(*in.Kind))
	}
	if in.Scope != nil {
		m.Scope = strings.TrimSpace(*in.Scope)
	}
	if in.Tags != nil {
		m.Tags = CleanTags(*in.Tags)
	}
	if in.Why != nil {
		m.Why = strings.TrimSpace(*in.Why)
	}
	if in.Status != nil {
		m.Status = *in.Status
		if m.Status != Superseded {
			m.SupersededBy = ""
		}
	}
	if in.Pinned != nil {
		m.Pinned = *in.Pinned
	}
}

// norm is a text as compared for sameness: case, spaces and the full stop
// at its end left out.
func norm(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	return strings.TrimRight(s, ".。!！ ")
}

// Save adds a memory from origin, with src where it came from (nil for
// none). A memory with the same text in the same scope, not archived, is
// not added again: it gets the source, the tags it lacked and the newer
// kind and why, and is returned with added false. A project scope's
// project is recorded when proj is given.
//
// One distilled from a conversation (FromInferred) is not added when the
// user threw the same text away before (dismissed), or set it aside in
// that scope: m is nil then, or the one set aside, and added false. One
// that is waiting To review, distilled, gets the source once a session
// (Confirms), and is in use once it is confirmed: Confirms sessions of the
// user's proposed it, from Confirms projects when it is global (#8712).
func Save(in Input, origin string, src *Source, proj *Project) (*Memory, bool, error) {
	return saveRecord(context.Background(), in, origin, src, proj)
}

func saveRecord(ctx context.Context, in Input, origin string, src *Source, proj *Project) (m *Memory, added bool, err error) {
	t := now()
	m = &Memory{Kind: Fact, Scope: Global, Origin: origin, Status: Active, Created: t, Updated: t}
	if origin == FromUser {
		m.Edited = t
	}
	apply(m, in)
	if err := check(m); err != nil {
		return nil, false, err
	}
	if src != nil {
		s := *src
		if s.At.IsZero() {
			s.At = t
		}
		m.Sources = []Source{s}
	}
	err = changeContext(ctx, func(f *file) error {
		if origin == FromInferred {
			n := norm(m.Text)
			if slices.Contains(f.Dismissed, n) {
				m = nil
				return errSkip
			}
			for _, o := range f.Memories {
				if o.Scope == m.Scope && (o.Status == Archived || o.Status == Superseded) && norm(o.Text) == n {
					m = o
					return errSkip
				}
			}
		}
		if proj != nil && proj.Key != "" && m.Scope == "project:"+proj.Key {
			notePro(f, proj)
		}
		for _, o := range f.Memories {
			if o.Scope != m.Scope || o.Status == Archived || o.Status == Superseded || norm(o.Text) != norm(m.Text) {
				continue
			}
			for _, tg := range m.Tags {
				if !slices.Contains(o.Tags, tg) {
					o.Tags = append(o.Tags, tg)
				}
			}
			if !o.Pinned && o.Origin != FromUser {
				o.Kind = m.Kind
				if m.Why != "" {
					o.Why = m.Why
				}
			}
			if o.Status == Candidate && m.Status == Active && (origin != FromInferred || o.Origin == FromInferred) {
				o.Status = Active
			}
			again := false
			if origin == FromInferred && o.Origin == FromInferred {
				// a session read again proposes what it did before: one
				// source a session, so it confirms nothing by itself
				n := len(m.Sources)
				m.Sources = slices.DeleteFunc(m.Sources, func(s Source) bool { return fromSession(o.Sources, s) })
				again = n > 0 && len(m.Sources) == 0
			}
			if !again {
				// said again: the same text saved, or another
				// conversation confirming it
				reinforce(o, t)
			}
			o.Sources = keepSources(append(o.Sources, m.Sources...))
			tagDriven(o)
			if origin == FromInferred && o.Origin == FromInferred && o.Status == Candidate && confirmed(o.Scope, o.Sources) {
				o.Status = Active
			}
			o.Updated = t
			if origin == FromUser {
				o.Edited = t
			}
			m = o
			f.tally().Updated++
			return nil
		}
		m.ID = newID()
		tagDriven(m)
		f.Memories = append(f.Memories, m)
		f.tally().created(origin)
		added = true
		return nil
	})
	if errors.Is(err, errSkip) {
		return m, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return m, added, nil
}

// Confirms is how many conversations must propose a distilled memory for
// it to be in use without the user keeping it: a second one saying the
// same is what tells a fact from one remark (#8712). A global one needs
// them in as many projects (confirmed).
const Confirms = 2

// confirmed says ss put a distilled memory of scope in use without the
// user keeping it: Confirms sessions whose words the user wrote said it.
// A program's words (Source.By) confirm nothing: a scheduled or headless
// run's prompt says the same every time. A global memory is given to
// every agent in every project, so its sessions come from Confirms
// projects too: text planted in one repository (a README, an issue)
// that the assistant says back in two of its conversations, with any
// words of the user's as the quote, stays To review. A source from
// before projects were recorded counts toward neither.
func confirmed(scope string, ss []Source) bool {
	sessions, projects := map[string]bool{}, map[string]bool{}
	for _, s := range ss {
		if s.Session == "" || s.By != "" {
			continue
		}
		sessions[s.Agent+"/"+s.Session] = true
		if s.Project != "" {
			projects[s.Project] = true
		}
	}
	return len(sessions) >= Confirms && (scope != Global || len(projects) >= Confirms)
}

// fromSession says s is from a session one of ss is from.
func fromSession(ss []Source, s Source) bool {
	if s.Session == "" {
		return false
	}
	return slices.ContainsFunc(ss, func(o Source) bool { return o.Agent == s.Agent && o.Session == s.Session })
}

// errSkip ends a change without writing it.
var errSkip = errors.New("nothing to change")

// keepSources keeps a memory's last 20 sources.
func keepSources(s []Source) []Source {
	if len(s) > 20 {
		s = s[len(s)-20:]
	}
	return s
}

func notePro(f *file, p *Project) {
	if f.Projects == nil {
		f.Projects = map[string]*Project{}
	}
	have := f.Projects[p.Key]
	if have == nil {
		have = &Project{Key: p.Key, Name: p.Name}
		f.Projects[p.Key] = have
	}
	if have.Name == "" {
		have.Name = p.Name
	}
	for _, r := range p.Roots {
		if r != "" && !slices.Contains(have.Roots, r) {
			have.Roots = append(have.Roots, r)
		}
	}
	if len(have.Roots) > 10 {
		have.Roots = have.Roots[len(have.Roots)-10:]
	}
}

// NoteProject records a project memories may be kept for, for its name to
// be shown and its folders known.
func NoteProject(p *Project) error {
	if p == nil || p.Key == "" {
		return nil
	}
	return change(func(f *file) error { notePro(f, p); return nil })
}

// Edit changes the memory with id. An edit by the user (byUser) makes it
// the user's: what is distilled or saved later never changes it.
func Edit(id string, in Input, byUser bool) (*Memory, error) {
	return editRecord(context.Background(), id, in, byUser, nil, nil)
}

func editRecord(ctx context.Context, id string, in Input, byUser bool, scopes []string, project *Project) (*Memory, error) {
	var out *Memory
	err := changeContext(ctx, func(f *file) error {
		m := find(f, id)
		if m == nil || scopes != nil && !slices.Contains(scopes, m.Scope) {
			return ErrNotFound
		}
		out = m
		if err := editIn(f, m, in, byUser); err != nil {
			return err
		}
		if project != nil && in.Scope != nil && ScopeOf(project) == m.Scope {
			notePro(f, project)
		}
		return nil
	})
	return out, err
}

// editIn applies in to m, held in f, as Edit does.
func editIn(f *file, m *Memory, in Input, byUser bool) error {
	c := *m
	apply(&c, in)
	if err := check(&c); err != nil {
		return err
	}
	if byUser && c.Status == Archived && m.Status != Archived {
		dismiss(f, m)
	}
	if byUser && (in.Text != nil || in.Kind != nil || in.Scope != nil || in.Why != nil) {
		c.Origin = FromUser
	}
	if !live(&c) {
		f.leaves(m, map[bool]string{true: ByYou, false: ByAgent}[byUser])
	}
	if c.Text != m.Text || c.Kind != m.Kind || c.Scope != m.Scope || c.Why != m.Why || c.Pinned != m.Pinned || !slices.Equal(c.Tags, m.Tags) {
		f.tally().Updated++
	}
	c.Updated = now()
	if byUser {
		c.Edited = c.Updated
	}
	*m = c
	return nil
}

// SetStatus gives the user's status to the memories with ids, in one
// write: those to review kept at once, or archived or brought back, as
// Edit would one by one (RealZeroP27 on X). An id no longer there is
// passed over; n is how many were changed, and none found is ErrNotFound.
// A status that isn't one changes nothing.
func SetStatus(status string, ids ...string) (n int, err error) {
	picked := setOf(ids)
	err = change(func(f *file) error {
		for _, m := range f.Memories {
			if !picked[m.ID] {
				continue
			}
			if err := editIn(f, m, Input{Status: &status}, true); err != nil {
				return err
			}
			n++
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		n = 0
	}
	return n, err
}

// setOf is ids as a set: the Memory tab's Select sends every memory
// listed, and a list scanned once a memory took 18,750 × 18,750 compares.
func setOf(ids []string) map[string]bool {
	s := make(map[string]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}

// Forget sets the memory with id aside (archived): out of searches and
// digests, kept to be brought back.
func Forget(id string) (*Memory, error) {
	s := Archived
	return Edit(id, Input{Status: &s}, false)
}

// Remove deletes the memories with ids for good.
func Remove(ids ...string) error {
	picked := setOf(ids)
	return change(func(f *file) error {
		n := len(f.Memories)
		f.Memories = slices.DeleteFunc(f.Memories, func(m *Memory) bool {
			if picked[m.ID] {
				f.leaves(m, ByYou)
				dismiss(f, m)
				removed(f, m.ID)
				return true
			}
			return false
		})
		if len(f.Memories) == n {
			return ErrNotFound
		}
		return nil
	})
}

// tagDriven tags m Automated when a program wrote every source of it
// (Driven), and says whether it did now.
func tagDriven(m *Memory) bool {
	if !Driven(m) || slices.Contains(m.Tags, Automated) {
		return false
	}
	m.Tags = append(m.Tags, Automated)
	return true
}

// MarkDriven gives the sources of memories found before a program's words
// were told from the user's (#9006) what by says wrote them, in one write,
// and tags Automated each memory every source of which a program wrote
// (Driven), so the Memory tab's search lists them for the user to look
// over. by is a lookup, not a read: it is called under memory's lock. It
// changes nothing else: no scope, status or text, and not when the memory
// was last changed, so what the user kept stays where they kept it. n is
// how many were tagged.
func MarkDriven(by func(Source) string) (n int, err error) {
	err = change(func(f *file) error {
		changed := false
		for _, m := range f.Memories {
			if m.Origin != FromInferred {
				continue
			}
			for i := range m.Sources {
				if m.Sources[i].By == "" {
					m.Sources[i].By = by(m.Sources[i])
					changed = changed || m.Sources[i].By != ""
				}
			}
			if tagDriven(m) {
				n++
			}
		}
		if !changed && n == 0 {
			return errSkip
		}
		return nil
	})
	if errors.Is(err, errSkip) {
		err = nil
	}
	return n, err
}
