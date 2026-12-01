package edit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func TestTOMLArrayTableEditsOnlyNamedEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	before := `# global
default_model = "native/a"
[[providers]]
name = "native"
models = [
  "a", # keep
  "b",
]
[providers.headers]
x = "keep"
[[ 'providers' ]]
name = 'magpie'
models = ["old"]
[providers.model_overrides."old"]
context_window = 10
note = """
[[providers]]
name = "fake"
"""
# keep the next section's comment
[[providers]]
name = "last"
models = ["z"]
[ui]
theme = "dark"
`
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	block := "[[providers]]\nname = \"magpie\"\nmodels = [\"new\"]\n[providers.model_overrides.\"new\"]\ncontext_window = 100\n"
	if err := SetTOMLArrayTable(path, "providers", "name", "magpie", block); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	keep := before[:strings.Index(before, "[[ 'providers' ]]")]
	tail := before[strings.Index(before, "# keep the next"):]
	if !strings.HasPrefix(string(got), keep) || !strings.HasSuffix(string(got), tail) || strings.Contains(string(got), "context_window = 10\n") {
		t.Fatalf("neighboring data or the owned subtree was edited incorrectly:\n%s", got)
	}
	if err := DelTOMLArrayTable(path, "providers", "name", "magpie"); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	if !strings.HasPrefix(string(got), keep) || !strings.HasSuffix(string(got), tail) || strings.Contains(string(got), `name = "magpie"`) {
		t.Fatalf("delete changed another entry:\n%s", got)
	}
}

func TestTOMLArrayTableRejectsAmbiguityAndInvalidInput(t *testing.T) {
	for _, input := range []string{
		"[[providers]]\nname = \"magpie\"\n[[providers]]\nname = \"magpie\"\n",
		"[[providers]]\nname = \"other\"\nname = \"duplicate\"\n",
		"[[providers]]\nname = [\n",
		"providers = [{ name = \"native\" }]\n",
	} {
		t.Run(input, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			os.WriteFile(path, []byte(input), 0o600)
			if err := SetTOMLArrayTable(path, "providers", "name", "magpie", "[[providers]]\nname = \"magpie\"\n"); err == nil {
				t.Fatal("accepted unsafe input")
			}
			got, _ := os.ReadFile(path)
			if string(got) != input {
				t.Fatalf("failed edit changed the file: %s", got)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := SetTOMLArrayTable(path, "providers", "name", "magpie", "[[providers]]\nname = \"foreign\"\n"); err == nil {
		t.Fatal("accepted a mismatching replacement")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("invalid replacement created a file")
	}
}

func TestTOMLTopKeepsCommentAndSpacing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("default_model  =  'native/a'  # chosen by me\n[ui]\ntheme = 'dark'\n"), 0o600)
	if err := SetTOMLTopPreserving(path, KV{Path: "default_model", Value: "magpie/group/code"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "default_model  =  \"magpie/group/code\"  # chosen by me\n[ui]\ntheme = 'dark'\n" {
		t.Fatalf("lost formatting: %s", got)
	}
}

func TestTOMLArrayTableInterleavedChildren(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	input := "[[providers]]\nname = \"magpie\"\n[ui]\ntheme = \"dark\"\n[providers.model_overrides.\"old\"]\ncontext_window = 10\n[[providers]]\nname = \"native\"\n"
	os.WriteFile(path, []byte(input), 0o600)
	if err := SetTOMLArrayTable(path, "providers", "name", "magpie", "[[providers]]\nname = \"magpie\"\nmodels = [\"new\"]\n"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if strings.Contains(string(got), "context_window = 10") || !strings.Contains(string(got), "[ui]\ntheme = \"dark\"") || !strings.Contains(string(got), "name = \"native\"") {
		t.Fatalf("interleaved subtree: %s", got)
	}
}

// SetTOMLArrayTables replaces every matching entry in one place, keeps the
// others and what lies between them, and a second run with the same blocks
// leaves the file's bytes and time alone.
func TestTOMLArrayTablesReplaceEveryMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	before := `default_model = { provider = "custom", model_id = "own" }

[[models]]
provider = "magpie"
model_id = "old-1"

[models.pricing]
output = 1.0

[[models]]
provider = "magpie"
model_id = "old-2"

[[models]]
provider = "custom"
model_id = "own"
[models.pricing]
output = 2.0

[[models]]
provider = "magpie"
model_id = "old-3"
[[command_policy.rules]]
pattern = "rm"
`
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	blocks := []string{
		"[[models]]\nprovider = \"magpie\"\nmodel_id = \"new-1\"\n\n[models.pricing]\noutput = 3.0\n",
		"[[models]]\nprovider = \"magpie\"\nmodel_id = \"new-2\"\n",
	}
	if err := SetTOMLArrayTables(path, "models", "provider", "magpie", blocks); err != nil {
		t.Fatal(err)
	}
	want := `default_model = { provider = "custom", model_id = "own" }

[[models]]
provider = "magpie"
model_id = "new-1"

[models.pricing]
output = 3.0

[[models]]
provider = "magpie"
model_id = "new-2"

[[models]]
provider = "custom"
model_id = "own"
[models.pricing]
output = 2.0

[[command_policy.rules]]
pattern = "rm"
`
	got, _ := os.ReadFile(path)
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := SetTOMLArrayTables(path, "models", "provider", "magpie", blocks); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	if string(got) != want {
		t.Fatalf("a second run changed the file:\n%s", got)
	}
	if st, err := os.Stat(path); err != nil || !st.ModTime().Equal(old) {
		t.Fatalf("a second run wrote the file again: %v %v", st.ModTime(), err)
	}

	if err := SetTOMLArrayTables(path, "models", "provider", "magpie", nil); err != nil {
		t.Fatal(err)
	}
	want = `default_model = { provider = "custom", model_id = "own" }

[[models]]
provider = "custom"
model_id = "own"
[models.pricing]
output = 2.0

[[command_policy.rules]]
pattern = "rm"
`
	got, _ = os.ReadFile(path)
	if string(got) != want {
		t.Fatalf("after removal got:\n%s\nwant:\n%s", got, want)
	}
}

func TestTOMLArrayTablesAppendAndRefuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("x = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetTOMLArrayTables(path, "models", "provider", "magpie", []string{"[[models]]\nprovider = \"magpie\"\nmodel_id = \"a\"\n"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "x = 1\n\n[[models]]\nprovider = \"magpie\"\nmodel_id = \"a\"\n" {
		t.Fatalf("append got %q", got)
	}
	for _, bad := range []string{
		"[[models]]\nprovider = \"other\"\n",
		"[[models]]\nprovider = \"magpie\"\n[[models]]\nprovider = \"magpie\"\n",
		"[[models]]\nprovider = \"magpie\"\n[ui]\nx = 1\n",
		"y = 2\n[[models]]\nprovider = \"magpie\"\n",
		"[models]\nprovider = \"magpie\"\n",
	} {
		if err := SetTOMLArrayTables(path, "models", "provider", "magpie", []string{bad}); err == nil {
			t.Errorf("block %q was taken", bad)
		}
	}
}

func TestTOMLArrayInsertPreservesChildOwnership(t *testing.T) {
	const native = `# native provider
[[ 'providers' ]]
name = "native"

[ui]
theme = "dark"

# native model settings
[providers.model_overrides.native_only]
context_window = 100
`
	const magpie = `[[providers]]
name = "magpie"

[providers.model_overrides.magpie_only]
context_window = 200
`
	const tail = `# managed by another tool
[[hooks]]
name = "keep"

`
	for _, api := range []struct {
		name string
		edit func(string, []byte) ([]byte, error)
	}{
		{"single", func(path string, raw []byte) ([]byte, error) {
			return RewriteTOMLArrayTable(path, raw, "providers", "name", "magpie", magpie)
		}},
		{"bulk", func(path string, raw []byte) ([]byte, error) {
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				return nil, err
			}
			if err := SetTOMLArrayTables(path, "providers", "name", "magpie", []string{magpie}); err != nil {
				return nil, err
			}
			return os.ReadFile(path)
		}},
	} {
		t.Run(api.name, func(t *testing.T) {
			for _, test := range []struct{ name, input, ending, first string }{
				{"same_array_child", native, native, "magpie"},
				{"unrelated_managed_tail", native + "\n" + tail, tail, "native"},
			} {
				t.Run(test.name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "config.toml")
					got, err := api.edit(path, []byte(test.input))
					if err != nil {
						t.Fatal(err)
					}
					var config struct {
						Providers []struct {
							Name      string
							Overrides map[string]struct {
								Context int `toml:"context_window"`
							} `toml:"model_overrides"`
						}
					}
					if err := toml.Unmarshal(got, &config); err != nil {
						t.Fatal(err)
					}
					if len(config.Providers) != 2 {
						t.Fatalf("expected two providers: %s", got)
					}
					want := map[string]struct {
						key     string
						context int
					}{
						"native": {"native_only", 100},
						"magpie": {"magpie_only", 200},
					}
					for _, provider := range config.Providers {
						override, ok := want[provider.Name]
						if !ok || len(provider.Overrides) != 1 || provider.Overrides[override.key].Context != override.context {
							t.Fatalf("wrong overrides for %q: %s", provider.Name, got)
						}
						delete(want, provider.Name)
					}
					if config.Providers[0].Name != test.first {
						t.Fatalf("unexpected provider order: %s", got)
					}
					if !strings.HasSuffix(string(got), test.ending) {
						t.Fatalf("changed managed tail: %s", got)
					}
				})
			}
		})
	}
}
