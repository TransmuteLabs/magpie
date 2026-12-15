package sessions

// What was said in every agent's sessions, searched at once (cryingLiu on
// X): the Sessions page's search across agents, and the magpie-sessions
// MCP server's search_sessions, which lets an agent find what was said in
// another agent's session.
//
// Reading every session file for each query is what the one-agent search
// does (SearchSession over the agent's sessions, 8 s at most), and over
// every agent it would be tens of gigabytes a query: this computer's
// Claude Code history is 29 GB in 7,390 files, Codex's 8 GB. So the words
// in them (the user's and the model's text, and the tools called and what
// they answered, as read_session shows them; not the model's thinking)
// are kept in an index, said-v3.db beside sessions.json: an SQLite FTS5
// table that keeps no text, only which words are in which session
// (content='', detail='none'). It is made the first time a search asks,
// in the background, the newest sessions first, and kept up to date from
// then on as sessions.json is: a Claude Code or Codex file that grew is
// read from where the last read ended, any other session again whole
// when its files changed. A search asks the index which sessions hold
// every word, then reads only those, the newest first, with
// searchSession, for the hit and the words round it; the index is never
// the answer, only which files are worth reading.
//
// Words are a letter-or-digit run, matched by their start ("auth" finds
// "authentication", not "oauth"); Chinese, Japanese and Korean have no
// spaces, so each two characters side by side are a word there. Text
// with URL escapes is kept with them undone too. An agent
// magpie may not read (Reads) is left out of the index the next time it
// is brought up to date, and out of every answer at once.

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/tidwall/gjson"
	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/extension"
)

// SaidHit is one session a search found, and the words round where.
type SaidHit struct {
	Session Session `json:"session"`
	Hit     Hit     `json:"hit"`
}

// SaidFound is what a search over every agent's sessions found: hits,
// the newest session first. Indexed of Total sessions are in the index;
// fewer while it is first made, when only those were searched. Cut: there
// may be more hits than were looked for. Listing: the sessions to index
// are still being found, the first time on a long history, so Indexed and
// Total don't say yet how much was searched.
type SaidFound struct {
	Hits    []SaidHit `json:"hits"`
	Indexed int       `json:"indexed"`
	Total   int       `json:"total"`
	Cut     bool      `json:"cut,omitempty"`
	// Slow: the search's time to read the sessions ran out before it
	// read all that may say it (Cut too); a higher limit finds no more
	Slow    bool `json:"slow,omitempty"`
	Listing bool `json:"listing,omitempty"`
	// LeftOut are the sessions that ran the search (SearchSaidSince's
	// not) and say it too, as agent:id
	LeftOut []string `json:"left_out,omitempty"`
}

// ErrNoWords: a search with no letter or digit to look for.
var ErrNoWords = errors.New("nothing to search for")

const (
	// saidStale: an index brought up to date this recently is searched
	// as it is (the page searches as the reader types)
	saidStale = 10 * time.Second
	// saidWait is how long a search waits for the index to be brought up
	// to date; one still being made first is searched as far as it got
	saidWait = 2 * time.Second
	// saidChunk is how many words of one read go in one row
	saidChunk = 50_000
	// saidWordMax is the runes of a word kept: a long run (a hash, base64)
	// is found by its start
	saidWordMax = 32
)

// saidSession is a session the index holds: its listing, and what says
// whether its file changed.
type saidSession struct {
	s    Session
	size int64 // the main file's
	sig  string
	// grow: its file is only ever added to (Claude Code's, Codex's), so
	// a longer one is read from where the last read ended
	grow bool
}

type saidIndex struct {
	where func() string // the index's file
	list  func(context.Context) ([]saidSession, error)

	mu       sync.Mutex
	db       *sql.DB
	file     string
	running  chan struct{} // closed when the refresh running ends
	at       time.Time     // when the last refresh finished
	sessions map[string]saidSession
	indexed  int
	total    int
	listed   bool        // the sessions to index were found once
	quit     atomic.Bool // the refresh running stops at its next session
}

var saidIdx = &saidIndex{where: SaidPath, list: saidSessions}

// SaidPath is the index's file.
//
// said-v1.db held the words of the text alone, so a word only a tool's
// call or answer had wasn't found (cryingLiu on X: tool output can be
// read but not searched); v2 holds them too, made anew, and v1's files
// are taken away when it is opened. v3 holds the words of text with URL
// escapes undone too (lucgry on Discord: api.example.com didn't find
// %2Fapi.example.com), which v2 never read, so it is made anew again.
func SaidPath() string { return filepath.Join(filepath.Dir(CachePath()), "said-v3.db") }

// saidOld are the files of the indexes before SaidPath's.
var saidOld = []string{"said-v1.db", "said-v2.db"}

// SearchSaid finds needle (NeedleOf) in what was said in every agent's
// sessions, or in agent's alone when it is given: at most limit hits.
func SearchSaid(ctx context.Context, needle, agent string, limit int) (SaidFound, error) {
	return SearchSaidSince(ctx, needle, agent, time.Time{}, limit)
}

// SearchSaidExcept finds needle in what was said in every agent's
// sessions, or in agent's alone when it is given, leaving out not's when
// it is given: at most limit hits. not's are left out before limit
// counts, so that the Sessions page's Other agents isn't filled by the
// agent shown above it (cryingLiu on X: 30 newer Codex sessions took
// every hit, and the one older Claude Code session wasn't shown on the
// Codex page).
func SearchSaidExcept(ctx context.Context, needle, agent, not string, limit int) (SaidFound, error) {
	return searchSaid(ctx, needle, saidPick{agent: agent, not: not}, limit)
}

// SearchSaidTyped is SearchSaid of only what the user typed in each
// session (SearchSessionTyped).
func SearchSaidTyped(ctx context.Context, needle, agent, not string, limit int) (SaidFound, error) {
	return searchSaid(ctx, needle, saidPick{agent: agent, not: not, typed: true}, limit)
}

// SearchSaidSince is SearchSaid of the sessions last used at since or
// after (`magpie sessions search --days`), leaving out the sessions it
// is run from (not, CallersOf): those that say needle are named in
// LeftOut instead.
func SearchSaidSince(ctx context.Context, needle, agent string, since time.Time, limit int, not ...Caller) (SaidFound, error) {
	return searchSaid(ctx, needle, saidPick{agent: agent, since: since}, limit, not...)
}

func searchSaid(ctx context.Context, needle string, pick saidPick, limit int, not ...Caller) (SaidFound, error) {
	if err := ctx.Err(); err != nil {
		return SaidFound{Hits: []SaidHit{}}, err
	}
	if len(saidTerms(needle)) == 0 {
		return SaidFound{Hits: []SaidHit{}}, ErrNoWords
	}
	prepareSourcesBeforeReadContext(ctx)
	return saidIdx.searchPick(ctx, needle, pick, limit, not...)
}

// SearchSaidOnce refreshes the index for a standalone command and then
// searches the rows committed within its indexing window, excluding callers.
func SearchSaidOnce(ctx context.Context, needle, agent string, since time.Time, limit int, wait time.Duration, progress func(indexed, total int), not ...Caller) (SaidFound, error) {
	if err := ctx.Err(); err != nil {
		return SaidFound{Hits: []SaidHit{}}, err
	}
	if len(saidTerms(needle)) == 0 {
		return SaidFound{Hits: []SaidHit{}}, ErrNoWords
	}
	prepareSourcesBeforeReadContext(ctx)
	return saidIdx.searchOnce(ctx, needle, agent, since, limit, wait, progress, not...)
}

func (x *saidIndex) searchOnce(ctx context.Context, needle, agent string, since time.Time, limit int, wait time.Duration, progress func(indexed, total int), not ...Caller) (SaidFound, error) {
	if err := x.ready(ctx, wait, progress); err != nil {
		return SaidFound{Hits: []SaidHit{}}, err
	}
	return x.searchSince(ctx, needle, agent, since, limit, false, not...)
}

func (x *saidIndex) ready(ctx context.Context, wait time.Duration, progress func(indexed, total int)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	db, err := x.open()
	if err != nil {
		return err
	}
	if progress != nil {
		done, gone := make(chan struct{}), make(chan struct{})
		// progress is not told anything once this returns
		defer func() { close(done); <-gone }()
		go func() {
			defer close(gone)
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					x.mu.Lock()
					n, of, listed := x.indexed, x.total, x.listed
					x.mu.Unlock()
					if listed {
						progress(n, of)
					}
				}
			}
		}()
	}
	if wait == 0 {
		wait = saidWait
	}
	x.fresh(ctx, db, wait, true)
	return ctx.Err()
}

// ForgetSaid closes the index, so a test's HOME can go: a refresh
// running stops after the session it is reading.
func ForgetSaid() {
	saidIdx.quit.Store(true)
	defer saidIdx.quit.Store(false)
	saidIdx.mu.Lock()
	run := saidIdx.running
	saidIdx.mu.Unlock()
	if run != nil {
		<-run
	}
	saidIdx.mu.Lock()
	defer saidIdx.mu.Unlock()
	if saidIdx.db != nil {
		saidIdx.db.Close()
	}
	saidIdx.db, saidIdx.file, saidIdx.sessions, saidIdx.at, saidIdx.indexed, saidIdx.total = nil, "", nil, time.Time{}, 0, 0
	saidIdx.listed = false
}

func (x *saidIndex) open() (*sql.DB, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	file := x.where()
	if x.db != nil && x.file == file {
		return x.db, nil
	}
	if x.db != nil {
		x.db.Close()
		x.db, x.sessions, x.at = nil, nil, time.Time{}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	for _, old := range saidOld {
		if old = filepath.Join(filepath.Dir(file), old); old != file {
			for _, f := range []string{old, old + "-wal", old + "-shm"} {
				os.Remove(f)
			}
		}
	}
	db, err := sql.Open("sqlite", sqliteURL(file, "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS files(key TEXT PRIMARY KEY, path TEXT NOT NULL, sig TEXT NOT NULL, upto INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS chunks(rowid INTEGER PRIMARY KEY, key TEXT NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS chunks_key ON chunks(key)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS said USING fts5(t, content='', contentless_delete=1, detail='none', tokenize='unicode61 remove_diacritics 2')`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	os.Chmod(file, 0o600)
	x.db, x.file = db, file
	return db, nil
}

// fresh starts bringing the index up to date, unless it was a moment
// ago, and waits for it at most wait.
func (x *saidIndex) fresh(ctx context.Context, db *sql.DB, wait time.Duration, standalone bool) {
	waiting, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if waiting.Err() != nil {
		return
	}
	x.mu.Lock()
	run := x.running
	if run == nil && !x.quit.Load() && time.Since(x.at) >= saidStale {
		run = make(chan struct{})
		x.running = run
		refresh := context.Background()
		if standalone {
			refresh = waiting
		}
		work := func() {
			complete := false
			defer func() {
				x.mu.Lock()
				x.running = nil
				if complete {
					x.at = time.Now()
				}
				close(run)
				x.mu.Unlock()
			}()
			complete = x.refresh(refresh, db)
		}
		if standalone {
			x.mu.Unlock()
			work()
			return
		}
		go work()
	}
	x.mu.Unlock()
	if run == nil {
		return
	}
	select {
	case <-run:
	case <-waiting.Done():
	}
}

// saidRow is what the index holds of a session.
type saidRow struct {
	path, sig string
	upto      int64
}

// refresh brings the index up to date with the sessions listed now: the
// newest first, so a search while it is first made finds the latest.
func (x *saidIndex) refresh(ctx context.Context, db *sql.DB) bool {
	snapshot, err := inspectHistoryPublication(ctx)
	if err != nil {
		return false
	}
	list, err := x.list(ctx)
	if err != nil || ctx.Err() != nil || !snapshot.current(ctx) {
		return false
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].s.Last.After(list[j].s.Last) })
	now := make(map[string]saidSession, len(list))
	for _, ss := range list {
		now[ss.s.Agent+":"+ss.s.ID] = ss
	}
	rows := map[string]saidRow{}
	if rs, err := db.QueryContext(ctx, `SELECT key, path, sig, upto FROM files`); err == nil {
		for rs.Next() {
			var k string
			var r saidRow
			if rs.Scan(&k, &r.path, &r.sig, &r.upto) == nil {
				rows[k] = r
			}
		}
		rs.Close()
	}
	done := 0
	for _, ss := range list {
		if ctx.Err() != nil {
			return false
		}
		if r, ok := rows[ss.s.Agent+":"+ss.s.ID]; ok && saidSame(ss, r) {
			if ss.s.source == nil && snapshot.native(ss.s.Agent) {
				done++
			} else if _, err := selectSessionHistoryOwner(ctx, ss.s); err == nil {
				done++
			}
		}
	}
	x.mu.Lock()
	x.sessions, x.indexed, x.total, x.listed = now, done, len(list), true
	x.mu.Unlock()
	// gone, or of an agent magpie may no longer read
	for k := range rows {
		if ctx.Err() != nil {
			return false
		}
		if _, ok := now[k]; !ok {
			saidDrop(ctx, db, k)
		}
	}
	for _, ss := range list {
		if x.quit.Load() || ctx.Err() != nil {
			return false
		}
		k := ss.s.Agent + ":" + ss.s.ID
		r, had := rows[k]
		if had && saidSame(ss, r) {
			continue
		}
		if !Reads(ss.s.Agent) {
			continue
		}
		var err error
		if had && ss.grow && r.path == ss.s.Path && strings.HasPrefix(r.sig, saidFormat(ss.s)) && ss.size >= r.upto {
			err = saidReadContext(ctx, db, k, ss, r.upto, false)
		} else {
			err = saidReadContext(ctx, db, k, ss, 0, true)
		}
		if err == nil {
			x.mu.Lock()
			x.indexed++
			x.mu.Unlock()
		}
	}
	return ctx.Err() == nil
}

// saidSame says whether the index holds a session as it is now.
func saidSame(ss saidSession, r saidRow) bool {
	format := saidFormat(ss.s)
	if r.path != ss.s.Path || !strings.HasPrefix(r.sig, format) {
		return false
	}
	if ss.grow {
		return r.upto == ss.size || r.upto == lineEnd(ss.s.Path, ss.size)
	}
	return r.sig == format+ss.sig
}

// saidFormat expires Claude-format rows made by the old line filter,
// which missed text on lines that also held a tool result.
func saidFormat(s Session) string {
	if s.source == nil {
		switch s.Agent {
		case "claude", "qoder", "qoder-cn":
			return "spoken-1/"
		}
	}
	return ""
}

func saidDrop(ctx context.Context, db *sql.DB, key string) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if saidDropIn(ctx, tx, key) == nil {
		tx.Commit()
	}
}

func saidDropIn(ctx context.Context, tx *sql.Tx, key string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM said WHERE rowid IN (SELECT rowid FROM chunks WHERE key = ?)`, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE key = ?`, key); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM files WHERE key = ?`, key)
	return err
}

// saidRead reads what was said in a session, from the byte from on when
// it grows (else whole, its rows dropped first), into the index.
func saidRead(db *sql.DB, key string, ss saidSession, from int64, whole bool) error {
	return saidReadContext(context.Background(), db, key, ss, from, whole)
}

func saidReadContext(ctx context.Context, db *sql.DB, key string, ss saidSession, from int64, whole bool) error {
	owner, err := selectSessionHistoryOwner(ctx, ss.s)
	if err != nil {
		return err
	}
	var chunks []string
	words := map[string]struct{}{}
	flush := func() {
		if len(words) == 0 {
			return
		}
		var b strings.Builder
		for w := range words {
			b.WriteString(w)
			b.WriteByte(' ')
		}
		chunks = append(chunks, b.String())
		clear(words)
	}
	read := saidReadOptions(ss.s)
	add := func(_ bool, p Part) bool {
		if indexed(p) {
			put := func(w string) { words[w] = struct{}{} }
			saidWords(p.Text, put)
			// and with its URL escapes undone: %2Fapi.example.com is
			// "2fapi" as written, and api.example.com found it not
			if plain, escaped := urlUnescaped(p.Text); escaped {
				saidWords(plain, put)
			}
			if len(words) >= saidChunk {
				flush()
			}
		}
		return true
	}
	upto := ss.size
	if ss.grow && owner.mode == historyNative {
		upto = lineEnd(ss.s.Path, ss.size)
		if whole {
			from = 0
		}
		read.span = &historySpan{from: from, to: upto}
	}
	err = owner.readParts(ctx, read, add)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if err := owner.check(ctx); err != nil {
		return err
	}
	flush()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if whole {
		if err := saidDropIn(ctx, tx, key); err != nil {
			return err
		}
	}
	if len(chunks) > 0 {
		insChunk, err := tx.PrepareContext(ctx, `INSERT INTO chunks(key) VALUES(?)`)
		if err != nil {
			return err
		}
		defer insChunk.Close()
		insSaid, err := tx.PrepareContext(ctx, `INSERT INTO said(rowid, t) VALUES(?, ?)`)
		if err != nil {
			return err
		}
		defer insSaid.Close()
		for _, c := range chunks {
			r, err := insChunk.ExecContext(ctx, key)
			if err != nil {
				return err
			}
			id, err := r.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := insSaid.ExecContext(ctx, id, c); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO files(key, path, sig, upto) VALUES(?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET path = excluded.path, sig = excluded.sig, upto = excluded.upto`, key, ss.s.Path, saidFormat(ss.s)+ss.sig, upto); err != nil {
		return err
	}
	if err := owner.check(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

// indexed says whether the index keeps a part's words: what the user or
// the model said, and a tool's call and its answer, which read_session
// shows too; not the model's thinking, nor what searched leaves out.
func indexed(p Part) bool {
	return said(p) || searched(p) && (p.Kind == "tool_use" || p.Kind == "tool_result")
}

// saidReadOptions keeps the inexpensive spoken index on history sources
// without bounded tool records. Codex can skip large tool records before
// decoding without dropping messages stored in those same files.
func saidReadOptions(s Session) historyRead {
	if s.source != nil || (s.Agent != "codex" && !ccCallAgent(s.Agent)) {
		return historyRead{spokenOnly: true}
	}
	if s.Agent != "codex" {
		return historyRead{}
	}
	return historyRead{keep: func(line []byte) bool {
		kind := gjson.GetBytes(line, "payload.type").Str
		switch kind {
		case "reasoning", "magpie_reasoning":
			return false
		case "function_call_output", "custom_tool_call_output":
			return len(line) <= transcriptMax
		default:
			return true
		}
	}}
}

// lineEnd is where the last whole line of a file ends, at or before size:
// a line still being written is read when it is whole.
func lineEnd(path string, size int64) int64 {
	f, err := os.Open(path)
	if err != nil {
		return size
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	for end := size; end > 0; {
		start := max(0, end-int64(len(buf)))
		n, err := f.ReadAt(buf[:end-start], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return size
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return start + int64(i) + 1
			}
		}
		end = start
	}
	return 0
}

// cjk is a letter written without spaces between words.
func cjk(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// saidRuns tells each a run of text the index keeps words of: letters
// and digits lowered, a run of Chinese, Japanese or Korean (han) apart.
func saidRuns(text string, each func(run []rune, han bool)) {
	var run []rune
	han := false
	end := func() {
		if len(run) > 0 {
			each(run, han)
			run = run[:0]
		}
	}
	for _, r := range text {
		switch {
		case cjk(r):
			if !han {
				end()
			}
			han = true
			run = append(run, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r):
			if han {
				end()
			}
			han = false
			run = append(run, unicode.ToLower(r))
		default:
			end()
		}
	}
	end()
}

// saidWords tells emit each word of text, as the index keeps them: a run
// of letters and digits (its first saidWordMax runes), and in Chinese,
// Japanese and Korean each two characters side by side, and the last
// one of a run alone, so that one character is found by its start.
func saidWords(text string, emit func(string)) {
	saidRuns(text, func(run []rune, han bool) {
		if !han {
			emit(string(run[:min(len(run), saidWordMax)]))
			return
		}
		for i := 0; i+1 < len(run); i++ {
			emit(string(run[i : i+2]))
		}
		emit(string(run[len(run)-1:]))
	})
}

// saidTerms are the FTS5 queries a needle's words make, each to be held
// by a session: a word by its start, two CJK characters side by side as
// they are, and one standing alone by its start.
func saidTerms(needle string) []string {
	var out []string
	seen := map[string]bool{}
	put := func(q string) {
		if !seen[q] {
			seen[q] = true
			out = append(out, q)
		}
	}
	saidRuns(needle, func(run []rune, han bool) {
		switch {
		case !han:
			put(`"` + string(run[:min(len(run), saidWordMax)]) + `"*`)
		case len(run) == 1:
			put(`"` + string(run) + `"*`)
		default:
			for i := 0; i+1 < len(run); i++ {
				put(`"` + string(run[i:i+2]) + `"`)
			}
		}
	})
	return out
}

// saidKeys are the sessions whose index holds every term.
func saidKeys(ctx context.Context, db *sql.DB, terms []string) (map[string]bool, error) {
	var keys map[string]bool
	for _, t := range terms {
		rs, err := db.QueryContext(ctx, `SELECT DISTINCT c.key FROM said JOIN chunks c ON c.rowid = said.rowid WHERE said MATCH ?`, t)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// a term FTS5 won't take narrows nothing: the files
			// are read for the words in any case
			continue
		}
		got := map[string]bool{}
		for rs.Next() {
			var k string
			if rs.Scan(&k) == nil && (keys == nil || keys[k]) {
				got[k] = true
			}
		}
		err = rs.Err()
		rs.Close()
		if err != nil {
			return nil, err
		}
		keys = got
		if len(keys) == 0 {
			break
		}
	}
	return keys, nil
}

// saidReadMost is how long a search reads the files the index named.
const saidReadMost = 6 * time.Second

func (x *saidIndex) search(ctx context.Context, needle, agent string, limit int) (SaidFound, error) {
	return x.searchPick(ctx, needle, saidPick{agent: agent}, limit)
}

func (x *saidIndex) searchSince(ctx context.Context, needle, agent string, since time.Time, limit int, refresh bool, not ...Caller) (SaidFound, error) {
	return x.searchPick(ctx, needle, saidPick{agent: agent, since: since, once: !refresh}, limit, not...)
}

// saidPick is which sessions a search reads: agent's alone when it is
// given, none of not's when it is, and those last used at since or after;
// and what of them, all that was said or what the user typed.
type saidPick struct {
	agent, not string
	since      time.Time
	once       bool
	typed      bool // only what the user typed (SearchSessionTyped)
}

func (p saidPick) has(s Session) bool {
	return (p.agent == "" || s.Agent == p.agent) && (p.not == "" || s.Agent != p.not) && !s.Last.Before(p.since)
}

func (x *saidIndex) searchPick(ctx context.Context, needle string, pick saidPick, limit int, not ...Caller) (out SaidFound, err error) {
	out = SaidFound{Hits: []SaidHit{}}
	terms := saidTerms(needle)
	if len(terms) == 0 {
		return out, ErrNoWords
	}
	snapshot, err := inspectHistoryPublication(ctx)
	if err != nil {
		return out, err
	}
	var matchedSelf []Session
	defer func() {
		if canceled := ctx.Err(); canceled != nil {
			out, err = SaidFound{Hits: []SaidHit{}}, canceled
		} else if !snapshot.current(ctx) {
			out, err = SaidFound{Hits: []SaidHit{}}, extension.ErrActionChanged
		}
		for _, hit := range out.Hits {
			if _, changed := selectSessionHistoryOwner(ctx, hit.Session); changed != nil {
				out, err = SaidFound{Hits: []SaidHit{}}, changed
				return
			}
		}
		if err != nil {
			return
		}
		for _, session := range matchedSelf {
			if _, changed := selectSessionHistoryOwner(ctx, session); changed != nil {
				out, err = SaidFound{Hits: []SaidHit{}}, changed
				return
			}
			out.LeftOut = append(out.LeftOut, SessionRef(session))
		}
		sort.Strings(out.LeftOut)
	}()
	if limit <= 0 {
		limit = 20
	}
	db, err := x.open()
	if err != nil {
		return out, err
	}
	if !pick.once {
		x.fresh(ctx, db, saidWait, false)
	}
	keys, err := saidKeys(ctx, db, terms)
	if err != nil {
		return out, err
	}
	x.mu.Lock()
	var found, self []saidSession
	for k := range keys {
		if ss, ok := x.sessions[k]; ok && pick.has(ss.s) && Reads(ss.s.Agent) {
			// left out before the reads, so that limit counts other
			// sessions only
			if calledFrom(ss.s, not) {
				self = append(self, ss)
			} else {
				found = append(found, ss)
			}
		}
	}
	out.Indexed, out.Total, out.Listing = x.indexed, x.total, !x.listed
	x.mu.Unlock()
	sort.SliceStable(found, func(i, j int) bool {
		if !found[i].s.Last.Equal(found[j].s.Last) {
			return found[i].s.Last.After(found[j].s.Last)
		}
		return found[i].s.ID < found[j].s.ID
	})
	options := func(s Session) historyRead {
		r := saidReadOptions(s)
		r.typed = pick.typed
		return r
	}
	reading, cancel := context.WithTimeout(ctx, saidReadMost)
	defer cancel()
	for _, ss := range found {
		if len(out.Hits) == limit || reading.Err() != nil {
			out.Cut = true
			break
		}
		h, ok, err := searchSessionParts(reading, ss.s, needle, options(ss.s))
		if err == nil && ok {
			out.Hits = append(out.Hits, SaidHit{Session: ss.s, Hit: h})
		}
		if reading.Err() != nil {
			out.Cut = true
			break
		}
	}
	for _, ss := range self {
		if reading.Err() != nil {
			break
		}
		if _, ok, err := searchSessionParts(reading, ss.s, needle, options(ss.s)); err == nil && ok {
			matchedSelf = append(matchedSelf, ss.s)
		}
	}
	out.Slow = errors.Is(reading.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	out.Cut = out.Cut || reading.Err() != nil
	return out, ctx.Err()
}

// saidSessions are every session whose conversation can be read, of the
// agents magpie may read, as the Sessions page lists them.
func saidSessions(ctx context.Context) ([]saidSession, error) {
	storeMu.RLock()
	defer storeMu.RUnlock()
	mu.Lock()
	defer mu.Unlock()
	loadCache()
	defer useDBs()()
	files, err := allFilesContext(ctx, &allKept[0], zcodeFiles)
	if err != nil {
		return nil, err
	}
	refreshContext(ctx, files, files)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	groups := byKey(files, nil)
	copies, branches := ccFamily(files)
	titles := codexTitleOf()
	price := func(string) *catalog.Price { return nil }
	out := make([]saidSession, 0, len(groups))
	for k, fs := range groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if copies[k] != "" || len(fs) == 0 || !HasTranscript(fs[0].agent) || !Reads(fs[0].agent) {
			continue
		}
		s, ok := assembleListed(fs, price, titles)
		if !ok || !readable(s) || s.Path == "" {
			continue
		}
		setBranch(&s, branches[k], groups)
		ss := saidSession{s: s}
		var mod modTime
		var size int64
		for _, f := range fs {
			size += f.size
			mod = max(mod, f.mod)
			if f.path == s.Path {
				ss.size = f.size
			}
		}
		ss.sig = strconv.FormatInt(size, 10) + "/" + strconv.FormatInt(int64(mod), 10)
		if s.Agent == "kirocrew" {
			ss.sig += "/" + fs[0].m().rev
		}
		ss.grow = saidGrows(s)
		out = append(out, ss)
	}
	return out, ctx.Err()
}

// saidGrows: a session whose file is only added to, line by line.
func saidGrows(s Session) bool {
	if s.source != nil {
		return false
	}
	switch s.Agent {
	case "claude", "qoder", "qoder-cn", "codex":
		return !packed(s.Path) && linesFile(s)
	}
	return false
}
