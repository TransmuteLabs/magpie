package gui

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/yetone/magpie/internal/library"
	"github.com/yetone/magpie/internal/memory"
)

// memoryView is the Library's Memory tab: every memory, newest change
// first, the projects they are kept for, and whether the agents ticked
// for instructions are given the digest.
type memoryView struct {
	Memories      []*memory.Memory           `json:"memories"`
	Projects      map[string]*memory.Project `json:"projects"`
	Digest        bool                       `json:"digest"`
	DigestOmitWhy bool                       `json:"digestOmitWhy"`
	Agents        []string                   `json:"agents"` // ticked for instructions
	// Suggestions are memories to make global, and procedures to make
	// skills (memory.Suggest)
	Suggestions []memory.Suggestion `json:"suggestions"`
	Stats       *memory.Report      `json:"stats,omitempty"`
	// GlobalKinds are the kinds a new memory holds everywhere by default,
	// the others in the project the tab is narrowed to (memory.DefaultScope)
	GlobalKinds []string `json:"globalKinds"`
}

func readMemory(statsDays int) (*memoryView, error) {
	snap, err := memory.ReadTabView(statsDays)
	if err != nil {
		return nil, err
	}
	on, agents, err := library.MemoryInInstructions()
	if err != nil {
		return nil, err
	}
	ms, ps, sg := snap.Memories, snap.Projects, snap.Suggestions
	if ms == nil {
		ms = []*memory.Memory{}
	}
	if ps == nil {
		ps = map[string]*memory.Project{}
	}
	if sg == nil {
		sg = []memory.Suggestion{}
	}
	return &memoryView{Memories: ms, Projects: ps, Digest: on, DigestOmitWhy: snap.DigestOmitWhy, Agents: agents, Suggestions: sg, Stats: snap.Stats, GlobalKinds: memory.GlobalKinds}, nil
}

// memoryChanged publishes the user's change to the agents' instructions
// and answers with the tab as it is now. A publish that fails is the
// change kept and not yet given out, said beside it.
func memoryChanged(rw http.ResponseWriter) {
	_, perr := library.PublishMemory(false)
	memoryResponse(rw, perr)
}

func memoryResponse(rw http.ResponseWriter, perr error) {
	v, err := readMemory(0)
	if err != nil {
		fail(rw, err)
		return
	}
	if perr != nil {
		writeJSON(rw, struct {
			*memoryView
			Problem string `json:"problem"`
		}{v, perr.Error()})
		return
	}
	writeJSON(rw, v)
}

func memoryRoutes(mux *http.ServeMux) {
	// the tab's numbers and trend: the last days' counts (memory.Stats),
	// 7 unless days says 30
	mux.HandleFunc("GET /api/memory/stats", func(rw http.ResponseWriter, r *http.Request) {
		n := 7
		switch d := r.URL.Query().Get("days"); d {
		case "", "7":
		case "30":
			n = 30
		default:
			http.Error(rw, "days is 7 or 30", http.StatusBadRequest)
			return
		}
		st, err := memory.Stats(n)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, st)
	})
	mux.HandleFunc("GET /api/memory", func(rw http.ResponseWriter, r *http.Request) {
		var n int
		switch r.URL.Query().Get("statsDays") {
		case "":
		case "7":
			n = 7
		case "30":
			n = 30
		default:
			http.Error(rw, "statsDays is 7 or 30", http.StatusBadRequest)
			return
		}
		v, err := readMemory(n)
		if err != nil {
			fail(rw, err)
			return
		}
		writeJSON(rw, v)
	})
	// a memory added, or one changed by its id: the user's own from then on
	mux.HandleFunc("POST /api/memory", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string `json:"id"`
			memory.Input
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		var err error
		if in.ID != "" {
			_, err = memory.Owner().Edit(in.ID, in.Input, true)
		} else {
			_, _, err = memory.Owner().Save(in.Input, memory.FromUser, nil, nil)
		}
		if err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	mux.HandleFunc("POST /api/memory/remove", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if len(in.IDs) == 0 {
			fail(rw, errors.New("name the memories to remove"))
			return
		}
		if err := memory.Owner().Remove(in.IDs...); err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	// some memories given one status at once: kept, archived or brought
	// back from the Memory tab's Select (RealZeroP27 on X)
	mux.HandleFunc("POST /api/memory/status", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs    []string `json:"ids"`
			Status string   `json:"status"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if len(in.IDs) == 0 {
			fail(rw, errors.New("name the memories to change"))
			return
		}
		if _, err := memory.Owner().SetStatus(in.Status, in.IDs...); err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	// a suggestion taken: memories learned in several projects made one
	// that holds everywhere, or a procedure made a skill of the library's
	mux.HandleFunc("POST /api/memory/promote", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if _, err := memory.Owner().Promote(in.IDs); err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	mux.HandleFunc("POST /api/memory/skill", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if _, _, err := library.MemorySkill(in.ID); err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	mux.HandleFunc("POST /api/memory/decline", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if err := memory.Owner().Decline(in.Key); err != nil {
			fail(rw, err)
			return
		}
		memoryChanged(rw)
	})
	mux.HandleFunc("POST /api/memory/digest", func(rw http.ResponseWriter, r *http.Request) {
		var in struct {
			On      *bool `json:"on"`
			OmitWhy *bool `json:"omitWhy"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			fail(rw, err)
			return
		}
		if in.On == nil && in.OmitWhy == nil {
			fail(rw, errors.New("specify on or omitWhy"))
			return
		}
		// whether the summary gives each memory's why (#7780): set, and
		// the agents' instructions written again, before the switch
		if in.OmitWhy != nil {
			if _, err := library.SetMemoryDigestOmitWhy(*in.OmitWhy); err != nil {
				fail(rw, err)
				return
			}
		}
		if in.On != nil {
			if _, err := library.SetMemoryInInstructions(*in.On); err != nil {
				fail(rw, err)
				return
			}
		}
		if in.OmitWhy != nil {
			memoryResponse(rw, nil)
			return
		}
		memoryChanged(rw)
	})
}
