package memory

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/extension/builtin/memorydigest"
	sdk "github.com/yetone/magpie/pkg/extension"
)

// The digest is the part of memory an agent is given in its instructions,
// so it knows the user's preferences and rules from its first word, before
// it thinks to search. It is fitted to a budget, measured as rendered,
// the memories worth most kept and the rest left out whole (fit), and
// changes only when Publish is called:
// when the user changes memory, and once a day for what agents saved
// meanwhile. An agent's instructions change mid-session only then, so the
// prompt caches built on them aren't thrown away at every save.
//
// Its text goes to every agent's model vendor: it names neither magpie nor
// any vendor, only the memories and how to read them.

// allBudget is how long, in characters, an agent's digest may be under its
// header: every part of it (the global memories, the agent's own, each
// project's) with their headings, measured as rendered. It is the whole
// the parts were held to before they were fitted together (#8875).
var allBudget = 8000

// What each part was held to before the parts were fitted together
// (#8875). An agent's digest still takes no more than its parts could
// then (roomFor), so no one's instructions grow on upgrade: the room moves
// between the parts, to the memories worth most, and no more is added.
const (
	wasGlobal  = 4000
	wasProject = 1500
	wasAgent   = 1000
)

var linkedDigestRenderer = memorydigest.Renderer()

// ranked is the memories in use, the most worth a place in a digest
// first: pinned, then by kind (Kinds: who the user is and how they want
// things before what happened), then the most strongly held (Strength:
// reinforced often and lately, or just saved), then the latest changed.
func ranked(ms []*Memory, t time.Time) []*Memory {
	pool := []*Memory{}
	strength := map[*Memory]float64{}
	for _, m := range ms {
		if m.Status == Active {
			pool = append(pool, m)
			strength[m] = Strength(m, t)
		}
	}
	slices.SortStableFunc(pool, func(a, b *Memory) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		if d := kindRank(a.Kind) - kindRank(b.Kind); d != 0 {
			return d
		}
		if c := cmp.Compare(strength[b], strength[a]); c != 0 {
			return c
		}
		if c := b.Updated.Compare(a.Updated); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return pool
}

// gives reports whether agent's digest gives memories of scope: every
// one but other agents' own.
func gives(scope, agent string) bool {
	return !strings.HasPrefix(scope, "agent:") || scope == "agent:"+agent
}

// roomFor is how long agent's digest may be: allBudget, or less when its
// parts, each at what it was held to before, came to less (a global part
// and one project's 5500), so the parts fitted together take no more than
// they did apart.
func roomFor(pool []*Memory, agent string) int {
	n := 0
	seen := map[string]bool{}
	for _, m := range pool {
		if !gives(m.Scope, agent) || seen[m.Scope] {
			continue
		}
		seen[m.Scope] = true
		switch {
		case strings.HasPrefix(m.Scope, "project:"):
			n += wasProject
		case strings.HasPrefix(m.Scope, "agent:"):
			n += wasAgent
		default:
			n += wasGlobal
		}
	}
	return min(n, allBudget)
}

func Indented(s, pad string) string {
	return memorydigest.Indented(s, pad)
}

// renderDigest selects the records and budget visible to one agent.
func renderDigest(f *file, pool []*Memory, agent string, renderer sdk.MemoryDigestRenderer) (map[string]string, error) {
	request := sdk.MemoryDigestRequest{
		Records:   make([]sdk.MemoryDigestRecord, 0, len(pool)),
		KindOrder: slices.Clone(Kinds),
		Ranked:    true,
		Budget:    roomFor(pool, agent),
	}
	scopes := map[string]bool{}
	for _, m := range pool {
		if !gives(m.Scope, agent) {
			continue
		}
		why := m.Why
		if f.DigestNoWhy {
			why = ""
		}
		request.Records = append(request.Records, sdk.MemoryDigestRecord{
			Text: m.Text, Why: why, Kind: m.Kind, Scope: m.Scope, Pinned: m.Pinned, Updated: m.Updated,
		})
		if key, project := strings.CutPrefix(m.Scope, "project:"); project && !scopes[m.Scope] {
			request.Projects = append(request.Projects, sdk.MemoryDigestProject{Scope: m.Scope, Location: projectLocation(f, key)})
		}
		scopes[m.Scope] = true
	}
	result, err := renderer.Render(request)
	if err != nil {
		return nil, fmt.Errorf("render Memory digest with %s: %w", renderer.Source, err)
	}
	for scope := range result.ByScope {
		if !scopes[scope] {
			return nil, fmt.Errorf("render Memory digest with %s: unselected scope %q", renderer.Source, scope)
		}
	}
	return result.ByScope, nil
}

// DigestOmitWhy reports whether published digests omit "(why: ...)" rationale
// suffixes while keeping each memory's Why stored (#7780).
func DigestOmitWhy() (bool, error) {
	if !mu.LockChecked() {
		return false, errStoreLock
	}
	defer mu.Unlock()
	if err := replay(); err != nil {
		return false, err
	}
	metadata, _, err := readMeta()
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return metadata.DigestNoWhy, err
}

// SetDigestOmitWhy sets whether published digests omit "(why: ...)" rationale
// suffixes and republishes the digest at once. It reports whether the
// published digest changed.
func SetDigestOmitWhy(omit bool) (changed bool, err error) {
	err = change(func(f *file) error {
		f.DigestNoWhy = omit
		var publishErr error
		changed, publishErr = publishSnapshot(f, now())
		return publishErr
	})
	return changed && err == nil, err
}

// Publish makes what memory holds now the digest agents are given. It
// reports whether any digest changed, for the caller to write it into the
// agents' instructions.
func Publish() (changed bool, err error) {
	return publish(false)
}

// PublishDue publishes when the digest was last published more than a day
// ago, and memory holds something or held something then. It reports
// whether any digest changed.
func PublishDue() (bool, error) {
	return publish(true)
}

func publish(due bool) (changed bool, err error) {
	err = change(func(f *file) error {
		at := now()
		if due && at.Sub(f.Published) < 24*time.Hour {
			return errSkip
		}
		if due && len(f.broken) == 0 && len(f.Memories) == 0 && len(f.Digest) == 0 && len(f.DigestFor) == 0 {
			return errSkip
		}
		var publishErr error
		changed, publishErr = publishSnapshot(f, at)
		return publishErr
	})
	if errors.Is(err, errSkip) {
		return false, nil
	}
	return changed && err == nil, err
}

func publishSnapshot(f *file, at time.Time) (bool, error) {
	if len(f.broken) != 0 {
		return false, errors.New("Memory digest snapshot has unreadable records")
	}
	renderer := linkedDigestRenderer
	pool := ranked(f.Memories, at)
	next, err := renderDigest(f, pool, "", renderer)
	if err != nil {
		return false, err
	}
	nextFor := make(map[string]map[string]string)
	for _, m := range pool {
		agent, personal := strings.CutPrefix(m.Scope, "agent:")
		if _, ready := nextFor[agent]; !personal || ready {
			continue
		}
		nextFor[agent], err = renderDigest(f, pool, agent, renderer)
		if err != nil {
			return false, err
		}
	}
	changed := !maps.Equal(f.Digest, next) || !maps.EqualFunc(f.DigestFor, nextFor, maps.Equal)
	f.Digest, f.DigestFor, f.Published = next, nextFor, at
	return changed, nil
}

// Digest is the published digest an agent is given: the global part, the
// agent's own, and each project's known here under its recorded folders, held
// to the whole budget, the projects with the newest memories first. ""
// when there is nothing, or memory can't be read (unknown: the
// caller keeps what the agent has).
func Digest(agent string) (string, error) {
	f, err := viewShared()
	if err != nil {
		return "", err
	}
	return composeDigest(f, agent)
}

func composeDigest(f *file, agent string) (string, error) {
	sections := f.Digest
	if personal, ok := f.DigestFor[agent]; agent != "" && ok {
		sections = personal
	}
	if len(sections) == 0 {
		return "", nil
	}
	// Keep every project in the published snapshot, including those synced from another machine.
	request := digestDelivery(f, sections, agent)
	request.Projects = slices.DeleteFunc(request.Projects, func(p sdk.MemoryDigestProject) bool {
		return !projectHere(f.Projects[strings.TrimPrefix(p.Scope, "project:")])
	})
	renderer := linkedDigestRenderer
	content, err := renderer.Compose(request)
	if err != nil {
		return "", fmt.Errorf("compose Memory digest with %s: %w", renderer.Source, err)
	}
	return content, nil
}

// projectHere keeps projects with a local directory or unknown roots
// Only roots known to be missing or not directories rule a project out
func projectHere(p *Project) bool {
	if p == nil || len(p.Roots) == 0 {
		return true
	}
	for _, root := range p.Roots {
		info, err := os.Stat(root)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return true
			}
		} else if info.IsDir() {
			return true
		}
	}
	return false
}

func digestDelivery(f *file, sections map[string]string, agent string) sdk.MemoryDigestDeliveryRequest {
	request := sdk.MemoryDigestDeliveryRequest{Global: sections[Global], Budget: allBudget}
	if agent != "" {
		request.Agent = sections["agent:"+agent]
	}
	latest := map[string]time.Time{}
	for _, memory := range f.Memories {
		if memory.Status == Active && strings.HasPrefix(memory.Scope, "project:") && memory.Updated.After(latest[memory.Scope]) {
			latest[memory.Scope] = memory.Updated
		}
	}
	for scope, markdown := range sections {
		key, project := strings.CutPrefix(scope, "project:")
		if !project {
			continue
		}
		request.Projects = append(request.Projects, sdk.MemoryDigestProject{
			Scope: scope, Location: projectLocation(f, key), Markdown: markdown, Updated: latest[scope],
		})
	}
	return request
}

func projectLocation(f *file, key string) string {
	if project := f.Projects[key]; project != nil && len(project.Roots) > 0 {
		return strings.Join(project.Roots, ", ")
	}
	return key
}
