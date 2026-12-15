package gui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/gwmw"
	"github.com/yetone/magpie/internal/masking"
	"github.com/yetone/magpie/internal/maskrec"
	"github.com/yetone/magpie/internal/redact"
	"github.com/yetone/magpie/internal/settings"
)

// previewMax is how much text the preview masks.
const previewMax = 64 << 10

// valuesMax is how many placeholders one /api/masking/values asks for.
const valuesMax = 2000

// maskedRecord is a record as the page shows it: each value says whether
// the masker still knows what it stood for, so the page offers to show it
// only where it can.
type maskedRecord struct {
	maskrec.Record
	// Key is a string, as gateway.Masked's: a JS number rounds it
	Key    int64         `json:"key,string"`
	Values []maskedValue `json:"values,omitempty"`
	// Held: memory has the record (maskrec.Held), so what its answer put
	// back is known, nothing put back included, whatever text is kept
	Held bool `json:"held,omitempty"`
	// Hidden: Show request content is off (hidesMaskedText), which is
	// why no text or value of it is shown, not a restart
	Hidden bool `json:"hidden,omitempty"`
	// Hits are the placeholders whose values the search found, for the
	// row to say which of its values it was listed for
	Hits []string `json:"hits,omitempty"`
}

type maskedValue struct {
	maskrec.Value
	Known bool `json:"known,omitempty"`
}

// A served Teller can restore more values than the page may display.
func teller(policy settings.RequestTextPolicy) gwmw.Teller {
	if policy.Hidden {
		return nil
	}
	m, _ := gwmw.Served()
	t, _ := m.(gwmw.Teller)
	return t
}

func previewValue(t gwmw.Teller, p string, key int64) (string, bool) {
	if t == nil || !redact.PreviewAllowed(p, key) {
		return "", false
	}
	return t.Value(p)
}

// Do expensive reads and encoding before the last policy check. Never
// hold the settings lock over a network write. Hidden reads only contain
// metadata, even if previews were enabled during the read.
func writeMaskPreview(rw http.ResponseWriter, r *http.Request, policy settings.RequestTextPolicy, v any) {
	rw.Header().Set("Cache-Control", "no-store")
	b, err := json.Marshal(v)
	if err != nil {
		fail(rw, err)
		return
	}
	if !policy.Hidden && (settings.ReadRequestTextPolicy() != policy || !policy.Use(nil)) {
		http.NotFound(rw, r)
		return
	}
	rw.Header().Set("Content-Type", "application/json")
	_, _ = rw.Write(append(b, '\n'))
}

// shownRecord is r as the page shows it; hide (Show request content
// off) leaves out the text around its values.
func shownRecord(r maskrec.Record, t gwmw.Teller, hide bool) maskedRecord {
	if hide || r.Hidden {
		r.Snips = nil
	}
	out := maskedRecord{Record: r, Key: r.Key, Held: maskrec.Held(r.Key), Hidden: hide || r.Hidden}
	// The page asks for every placeholder, including unknown ones.
	// A hidden row must never give it a reusable lookup key.
	out.Back = nil
	for i, v := range r.Values {
		mv := maskedValue{Value: v}
		later := redact.PreviewAllowed(v.Placeholder, 0) && !redact.PreviewAllowed(v.Placeholder, r.Key)
		if hide || r.Hidden || later {
			if v.Placeholder != "" {
				mv.Placeholder = "hidden-" + strconv.Itoa(i+1)
			}
		} else {
			_, mv.Known = previewValue(t, v.Placeholder, r.PreviewKey())
		}
		if n := r.Back[v.Placeholder]; n != 0 {
			if out.Back == nil {
				out.Back = make(map[string]int)
			}
			out.Back[mv.Placeholder] = n
		}
		out.Values = append(out.Values, mv)
	}
	return out
}

// searchMax is the longest search the records take, in characters.
const searchMax = 200

// maskSearcher is a search of the records for a word: what each value
// it looks at stood for comes from the masker's memory, in this process,
// and goes nowhere else.
type maskSearcher struct {
	q, p    string // q lower-cased, and as typed for a placeholder
	t       gwmw.Teller
	hit     map[string]bool
	unknown bool
}

// maskSearch is the search for q, trimmed and cut to searchMax
// characters; nil when there is nothing to search for.
func maskSearch(q string, t gwmw.Teller) *maskSearcher {
	q = strings.TrimSpace(q)
	if r := []rune(q); len(r) > searchMax {
		q = string(r[:searchMax])
	}
	if q == "" {
		return nil
	}
	return &maskSearcher{q: strings.ToLower(q), p: q, t: t, hit: map[string]bool{}}
}

// takes says whether v's value has the search in it, whatever its case,
// or its placeholder is the search; a value the masker doesn't know is
// counted as unknown.
func (s *maskSearcher) takes(key int64, v maskrec.Value) bool {
	if key < 0 || v.Placeholder != s.p && !redact.PreviewAllowed(v.Placeholder, key) {
		s.unknown = true
		return false
	}
	if hit, seen := s.hit[v.Placeholder]; seen {
		return hit
	}
	hit := v.Placeholder == s.p
	if !hit {
		val, ok := "", false
		if s.t != nil {
			val, ok = s.t.Value(v.Placeholder)
		}
		if !ok {
			s.unknown = true
			return false
		}
		hit = strings.Contains(strings.ToLower(val), s.q)
	}
	s.hit[v.Placeholder] = hit
	return hit
}

// maskingRoutes are Settings → Privacy's record of what masking swapped:
//   - GET /api/masking/summary?days= is maskrec.Sum;
//   - GET /api/masking/records?before=&limit=&kind=&by=&agent=&provider=&blocked=&q=
//     a page of records, newest first (kind may list several, split by
//     commas; blocked=1 keeps the requests held back; q keeps those with a
//     value that has q in it, whatever its case, or whose placeholder is
//     q, as maskSearch reads them: r3inbowari on X asked to find whether
//     a word was masked);
//   - GET /api/masking/record?key= one record;
//   - GET /api/masking/value?p= what a placeholder stood for, while this
//     magpie's masker remembers it (404 after a restart: it is never on
//     disk);
//   - GET /api/masking/sent?key= the body a record's request went to its
//     vendor with, masked, while this magpie keeps it (the latest
//     maskrec keeps; 404 after a restart);
//   - POST /api/masking/values {ps} what each placeholder stood for, of
//     those the masker still remembers, for the page to show the request
//     as the agent sent it;
//   - POST /api/masking/clear deletes every record kept (maskrec.Clear),
//     at once rather than after 30 days (maxyou2090 on Discord);
//   - POST /api/masking/preview {text} the text as a vendor would get it
//     under the settings now, and what was found, each told by its kind
//     and hint, never its value; nothing of it is remembered (#1977);
//   - POST /api/masking/allow {p} adds what a placeholder stood for to
//     Never mask (settings' RedactAllow, which redact-allow sets whole),
//     so a value masked by mistake goes as written from the next request
//     on (yew_fence on Discord). The masker is asked for the value, so
//     only one it masked is added; 404 once it no longer knows it.
//
// With Show request content off (gateway.HidesRequestText) none of them
// tells what a request said: no value, no snip and no request as sent
// (teller, shownRecord), as after a restart.
func maskingRoutes(mux *http.ServeMux, w Windows) {
	// Settings › Privacy's Import of every masking setting (masking.Set),
	// as another magpie's Copy wrote it: in place of this one's, the rest
	// of the settings kept, all of it or none (eachg0 on X)
	mux.HandleFunc("POST /api/masking/import", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if err := masking.Import([]byte(in.Text)); err != nil {
			fail(rw, err)
			return
		}
		writeSettingsState(rw, r, isWeb(w))
	})
	// Settings › Privacy's Export › Save as a file (JenrySun on X): Masked
	// words or Never mask as saved, a word a line, as Import… takes them
	// back, written to Downloads beside any earlier one
	mux.HandleFunc("POST /api/masking/words/export", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			List string `json:"list"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		path, n, err := saveMaskWords(in.List, downloads())
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, map[string]any{"path": tilde(path), "n": n})
	})
	mux.HandleFunc("POST /api/masking/allow", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		var in struct {
			P string `json:"p"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		v, ok := previewValue(teller(policy), in.P, 0)
		if !ok {
			http.NotFound(rw, r)
			return
		}
		// Serialize the grant check with local settings changes.
		expired := errors.New("masking preview expired")
		err := settings.Edit(func(s *settings.Settings) error {
			if s.HideRequestText || !policy.Use(nil) {
				return expired
			}
			s.RedactAllow = append(s.RedactAllow, v)
			return nil
		})
		if errors.Is(err, expired) {
			http.NotFound(rw, r)
			return
		}
		if err != nil {
			fail(rw, err)
			return
		}
		writeSettingsState(rw, r, isWeb(w))
	})
	mux.HandleFunc("POST /api/masking/preview", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4*previewMax)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if len(in.Text) > previewMax {
			in.Text = strings.ToValidUTF8(in.Text[:previewMax], "")
		}
		text, hits, off, err := gateway.PreviewMasking(r.Context(), in.Text)
		if err != nil {
			fail(rw, err)
			return
		}
		type hit struct {
			Kind        string `json:"kind"`
			By          string `json:"by"`
			Action      string `json:"action,omitempty"`
			Placeholder string `json:"placeholder"`
			Head        string `json:"head,omitempty"`
			Len         int    `json:"len"`
		}
		out := []hit{}
		for _, h := range hits {
			out = append(out, hit{h.Kind, h.By, h.Action, h.Placeholder, h.Head, h.Len})
		}
		writeJSON(rw, map[string]any{"text": text, "hits": out, "off": off})
	})
	mux.HandleFunc("POST /api/masking/clear", func(rw http.ResponseWriter, r *http.Request) {
		if err := maskrec.Clear(); err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, map[string]bool{"cleared": true})
	})
	mux.HandleFunc("GET /api/masking/summary", func(rw http.ResponseWriter, r *http.Request) {
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		writeJSON(rw, maskrec.Sum(min(max(days, 1), 30)))
	})
	mux.HandleFunc("GET /api/masking/records", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		q := r.URL.Query()
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		f := maskrec.Filter{Kind: q.Get("kind"), By: q.Get("by"), Agent: q.Get("agent"), Provider: q.Get("provider"), Blocked: q.Get("blocked") == "1"}
		t := teller(policy)
		s := maskSearch(q.Get("q"), t)
		if s != nil {
			f.Value = s.takes
		}
		hide := policy.Hidden
		rs, more := maskrec.List(before, min(max(limit, 1), 200), f)
		out := []maskedRecord{}
		for _, rec := range rs {
			mr := shownRecord(rec, t, hide)
			if s != nil {
				for i, v := range rec.Values {
					if s.takes(rec.PreviewKey(), v) {
						mr.Hits = append(mr.Hits, mr.Values[i].Placeholder)
					}
				}
			}
			out = append(out, mr)
		}
		res := map[string]any{"records": out, "more": more}
		if s != nil {
			// some value looked at that the masker no longer knows: masked
			// before magpie last started, so the search can't tell it
			res["unknown"] = s.unknown
		}
		writeMaskPreview(rw, r, policy, res)
	})
	mux.HandleFunc("GET /api/masking/record", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		key, _ := strconv.ParseInt(r.URL.Query().Get("key"), 10, 64)
		rec, ok := maskrec.Get(key)
		if !ok {
			http.NotFound(rw, r)
			return
		}
		t := teller(policy)
		writeMaskPreview(rw, r, policy, shownRecord(rec, t, policy.Hidden))
	})
	mux.HandleFunc("GET /api/masking/value", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		rw.Header().Set("Cache-Control", "no-store")
		v, ok := previewValue(teller(policy), r.URL.Query().Get("p"), 0)
		if !ok {
			http.NotFound(rw, r)
			return
		}
		writeMaskPreview(rw, r, policy, map[string]string{"value": v})
	})
	mux.HandleFunc("GET /api/masking/sent", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		rw.Header().Set("Cache-Control", "no-store")
		key, _ := strconv.ParseInt(r.URL.Query().Get("key"), 10, 64)
		if policy.Hidden {
			http.NotFound(rw, r)
			return
		}
		body, ok := maskrec.SentOf(key)
		if !ok {
			http.NotFound(rw, r)
			return
		}
		writeMaskPreview(rw, r, policy, map[string]string{"body": body})
	})
	mux.HandleFunc("POST /api/masking/values", func(rw http.ResponseWriter, r *http.Request) {
		policy := settings.ReadRequestTextPolicy()
		rw.Header().Set("Cache-Control", "no-store")
		var in struct {
			Ps []string `json:"ps"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		out := map[string]string{}
		if t := teller(policy); t != nil {
			for _, p := range in.Ps[:min(len(in.Ps), valuesMax)] {
				if v, ok := previewValue(t, p, 0); ok {
					out[p] = v
				}
			}
		}
		writeMaskPreview(rw, r, policy, map[string]any{"values": out})
	})
}

// maskWordFiles names the word lists Export saves, by the page's key.
var maskWordFiles = map[string]string{"words": "magpie-masked-words", "allow": "magpie-never-mask"}

// saveMaskWords writes the saved list (Masked words or Never mask) into
// dir, a word a line, and says where and how many. A settings file that
// can't be read is an error, never an empty file.
func saveMaskWords(list, dir string) (string, int, error) {
	stem, ok := maskWordFiles[list]
	if !ok {
		return "", 0, fmt.Errorf("no word list %q", list)
	}
	s, err := settings.LoadChecked()
	if err != nil {
		return "", 0, err
	}
	words := s.RedactWords
	if list == "allow" {
		words = s.RedactAllow
	}
	if len(words) == 0 {
		return "", 0, errors.New("the list has no words")
	}
	var b strings.Builder
	for _, w := range words {
		b.WriteString(w)
		b.WriteByte('\n')
	}
	path, err := saveDownload(dir, stem, ".txt", strings.NewReader(b.String()))
	return path, len(words), err
}
