package memembed

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/yetone/magpie/internal/pii/guard"
)

var (
	IndexForTest           = index
	CacheDirForTest        = dir
	SetIndexFailureForTest = setIndexFailure
)

func VectorCountForTest(path string) int { return len(readVecs(path)) }

func WritePeerVectorForTest(path, text, why string) error {
	peer := &vecs{path: path, m: readVecs(path)}
	if peer.m == nil {
		peer.m = make(map[[32]byte][]float32)
	}
	peer.put(key(text, why), make([]float32, guard.EmbedDim))
	return peer.save()
}

func TestVectorReloadKeepsOnlyUnpublishedLocalWrites(t *testing.T) {
	ModelHomeForTest(t, t.TempDir())
	path := filepath.Join(dir(), "vectors.bin")
	dropped, added, pending := [32]byte{1}, [32]byte{2}, [32]byte{3}
	vector := make([]float32, guard.EmbedDim)
	peer := &vecs{path: path, m: map[[32]byte][]float32{dropped: vector}}
	if err := peer.save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	local := vectors()
	if _, ok := local.get(dropped); !ok {
		t.Fatal("local cache did not load the original vector")
	}
	local.put(pending, vector)
	peer.m = map[[32]byte][]float32{added: vector}
	if err := peer.save(); err != nil {
		t.Fatal(err)
	}
	got := vectors()
	for key, want := range map[[32]byte]bool{dropped: false, added: true, pending: true} {
		if _, present := got.get(key); present != want {
			t.Errorf("vector %d present=%v, want %v", key[0], present, want)
		}
	}
	if err := got.save(); err != nil {
		t.Fatal(err)
	}
	peer.m = map[[32]byte][]float32{}
	if err := peer.save(); err != nil {
		t.Fatal(err)
	}
	if got := vectors(); len(got.m) != 0 {
		t.Errorf("retained %d vectors after the peer published an empty snapshot", len(got.m))
	}
}

type testEmbedder func(string) []float32

func (embed testEmbedder) Embed(text string) []float32 { return embed(text) }

func UseEmbedderForTest(embed func(string) []float32) {
	loadModel = func(string) (embedder, error) { return testEmbedder(embed), nil }
}

func ModelHomeForTest(t *testing.T, path string) {
	t.Helper()
	previousRoot, previousState, previousLoad := Root, StatePath, loadModel
	Root = func() string { return filepath.Join(path, "model") }
	StatePath = func() string { return filepath.Join(path, "memory-semantic.json") }
	t.Cleanup(func() {
		Root, StatePath, loadModel = previousRoot, previousState, previousLoad
		unload()
		store.mu.Lock()
		store.v = nil
		store.mu.Unlock()
		setIndexFailure(nil)
	})
}

func SparseModelForTest(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, modelFile := range files {
		path := filepath.Join(dir(), filepath.Base(modelFile.path))
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, modelFile.size); err != nil {
			t.Fatal(err)
		}
	}
}
