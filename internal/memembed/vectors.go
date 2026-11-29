package memembed

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/pii/guard"
)

// vectors.bin, in the model's folder: "MEV1", the vectors' length as a
// little-endian uint32, then one record a text read: its sha256 and its
// vector, little-endian float32s. A file that can't be read whole is read
// as none: the memories are read again, which is all it costs.

var magic = []byte("MEV1")

type vecs struct {
	mu   sync.Mutex
	path string
	m    map[[32]byte][]float32
	// Writes made here since the last successful publication.
	pending map[[32]byte]uint64
	serial  uint64
	// seen is vectors.bin as last read or written here: another magpie's
	// write (the app beside magpie serve --web) is read again when it
	// differs
	seen os.FileInfo
}

var store struct {
	mu         sync.Mutex
	v          *vecs
	generation indexGeneration
}

// vectors holds the current switch generation and follows writes by other
// Magpie processes. New vectors pending publication stay in memory.
func vectors() *vecs {
	generation, _ := readIndexGeneration()
	return vectorsAt(generation)
}

func vectorsAt(generation indexGeneration) *vecs {
	store.mu.Lock()
	defer store.mu.Unlock()
	path := filepath.Join(dir(), "vectors.bin")
	if store.v == nil || store.v.path != path || !store.generation.same(generation) {
		fi, _ := os.Stat(path)
		m := readVecs(path)
		if m == nil {
			m = make(map[[32]byte][]float32)
			fi = nil // try again if the file could not be read
		}
		store.v = &vecs{path: path, m: m, seen: fi}
		store.generation = generation
		return store.v
	}
	vs := store.v
	vs.mu.Lock()
	defer vs.mu.Unlock()
	fi, err := os.Stat(path)
	if err != nil || vs.seen != nil && os.SameFile(fi, vs.seen) && fi.Size() == vs.seen.Size() && fi.ModTime().Equal(vs.seen.ModTime()) {
		return vs
	}
	m := readVecs(path)
	if m == nil {
		return vs
	}
	for k := range vs.pending {
		if _, ok := m[k]; !ok {
			m[k] = vs.m[k]
		} else {
			delete(vs.pending, k)
		}
	}
	vs.m, vs.seen = m, fi
	return vs
}

func readVecs(path string) map[[32]byte][]float32 {
	b, err := os.ReadFile(path)
	if err != nil || len(b) < 8 || !bytes.Equal(b[:4], magic) || binary.LittleEndian.Uint32(b[4:8]) != guard.EmbedDim {
		return nil
	}
	rec := 32 + 4*guard.EmbedDim
	b = b[8:]
	if len(b)%rec != 0 {
		return nil
	}
	m := make(map[[32]byte][]float32, len(b)/rec)
	for ; len(b) > 0; b = b[rec:] {
		var k [32]byte
		copy(k[:], b[:32])
		v := make([]float32, guard.EmbedDim)
		for i := range v {
			v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[32+4*i:]))
		}
		m[k] = v
	}
	return m
}

func (vs *vecs) get(k [32]byte) ([]float32, bool) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	v, ok := vs.m[k]
	return v, ok
}

func (vs *vecs) put(k [32]byte, v []float32) {
	vs.mu.Lock()
	vs.m[k] = v
	vs.serial++
	if vs.pending == nil {
		vs.pending = make(map[[32]byte]uint64)
	}
	vs.pending[k] = vs.serial
	vs.mu.Unlock()
}

// prune drops the vectors of texts not in keep and reports whether the
// remaining snapshot needs to be written.
func (vs *vecs) prune(keep map[[32]byte]bool) bool {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	gone := false
	for k := range vs.m {
		if !keep[k] {
			delete(vs.m, k)
			delete(vs.pending, k)
			gone = true
		}
	}
	return gone || len(vs.pending) != 0
}

// save writes them through a temp file renamed over the last.
func (vs *vecs) save() error {
	vs.mu.Lock()
	serial := vs.serial
	b := make([]byte, 0, 8+len(vs.m)*(32+4*guard.EmbedDim))
	b = append(b, magic...)
	b = binary.LittleEndian.AppendUint32(b, guard.EmbedDim)
	for k, v := range vs.m {
		b = append(b, k[:]...)
		for _, f := range v {
			b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
		}
	}
	vs.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(vs.path), 0o755); err != nil {
		return err
	}
	if err := edit.WriteAtomic(vs.path, b); err != nil {
		vs.mu.Lock()
		vs.seen = nil // recheck the on-disk snapshot, including pruned keys
		vs.mu.Unlock()
		return err
	}
	fi, err := os.Stat(vs.path)
	vs.mu.Lock()
	if err == nil {
		vs.seen = fi
	}
	for k, write := range vs.pending {
		if write <= serial {
			delete(vs.pending, k)
		}
	}
	vs.mu.Unlock()
	return nil
}
