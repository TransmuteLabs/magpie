package extension

import (
	"encoding/json"
	"strings"
	"testing"
)

func agentMetadataFixture() Manifest {
	return Manifest{
		Schema: ManifestSchema, ID: "fixture-agent", Version: "1.0.0", Runtime: "exec", Entry: "worker",
		Contract: Contract{Version: APIVersion{Major: 1, Minor: 5}, Capabilities: []Capability{AgentWiring}},
		Agents: []AgentDescriptor{{
			ID: "native-profile", Name: "Native profile", Bin: "fixture-editor",
			Fields:  []AgentField{{Key: "model", Label: "Model"}},
			Aliases: []string{"native-profile-cli"}, UA: []string{"fixture-agent/"},
			Launch: &AgentLaunch{
				Env:  map[string]string{"FIXTURE_URL": "{url}", "FIXTURE_KEY": "{key}"},
				Args: map[string]string{"--mode": "native"}, Model: "--model", Plain: []string{"login"},
			},
			Profile: &AgentProfile{Target: "fixture-base"},
			Library: &AgentLibrary{
				Instructions: ".fixture/AGENTS.md", MCP: ".fixture/mcp.json", MCPFormat: "claude", Skills: ".fixture/skills",
			},
		}},
	}
}

func TestAgentMetadataFreeHandMCPFormat(t *testing.T) {
	manifest := agentMetadataFixture()
	library := manifest.Agents[0].Library
	library.MCP, library.MCPFormat = ".freehand/config.json", "freehand"
	if err := manifest.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := library.Resolve(t.TempDir()).MCPFormat; got != "freehand" {
		t.Fatalf("resolved MCP format %q", got)
	}
	library.MCPFormat = "unknown-format"
	if err := manifest.Validate(); err == nil {
		t.Fatal("accepted unknown MCP format")
	}
}

func TestAgentMetadataRequiresFiveAndPreservesLegacy(t *testing.T) {
	manifest := agentMetadataFixture()
	if err := manifest.Validate(); err != nil {
		t.Fatal(err)
	}
	manifest.Contract.Version.Minor = 4
	if err := manifest.Validate(); err == nil {
		t.Fatal("SDK 1.4 accepted launch/profile metadata")
	}
	manifest.Agents[0] = AgentDescriptor{ID: "editor", Name: "Editor"}
	if err := manifest.Validate(); err != nil {
		t.Fatal("legacy ID/name descriptor stopped working:", err)
	}
}

func TestAgentMetadataRejectsInvalidAuthorityAndLaunch(t *testing.T) {
	for name, alter := range map[string]func(*Manifest){
		"self profile":      func(value *Manifest) { value.Agents[0].Profile.Target = value.Agents[0].ID },
		"root profile":      func(value *Manifest) { value.Agents[0].Profile.Target = "magpie" },
		"duplicate aliases": func(value *Manifest) { value.Agents[0].Aliases = []string{"same", "same"} },
		"own alias":         func(value *Manifest) { value.Agents[0].Aliases = []string{value.Agents[0].ID} },
		"foreign descriptor alias": func(value *Manifest) {
			value.Agents = append(value.Agents, AgentDescriptor{ID: "native-profile-cli", Name: "Another"})
		},
		"unsafe environment name": func(value *Manifest) { value.Agents[0].Launch.Env["BAD-NAME"] = "value" },
		"control environment":     func(value *Manifest) { value.Agents[0].Launch.Env["VALUE"] = "x\ncommand" },
		"unsafe flag":             func(value *Manifest) { value.Agents[0].Launch.Model = "--model;command" },
		"plain shell pattern":     func(value *Manifest) { value.Agents[0].Launch.Plain = []string{"*"} },
		"missing launch binary": func(value *Manifest) {
			value.Agents[0].Bin, value.Agents[0].Profile = "", nil
		},
		"configuration not declared": func(value *Manifest) {
			value.Agents[0].Profile = nil
			value.Agents[0].Launch.Args["--settings"] = "{config}"
		},
		"escaping library":     func(value *Manifest) { value.Agents[0].Library.Skills = "../outside" },
		"absolute library":     func(value *Manifest) { value.Agents[0].Library.MCP = "/etc/mcp.json" },
		"missing MCP format":   func(value *Manifest) { value.Agents[0].Library.MCPFormat = "" },
		"empty user agent":     func(value *Manifest) { value.Agents[0].UA = []string{""} },
		"duplicate user agent": func(value *Manifest) { value.Agents[0].UA = []string{"Agent/", "agent/"} },
	} {
		t.Run(name, func(t *testing.T) {
			manifest := agentMetadataFixture()
			alter(&manifest)
			if err := manifest.Validate(); err == nil {
				t.Fatal("invalid agent metadata was accepted")
			}
		})
	}
}

func TestAgentMetadataCloneOwnsNestedDeclarations(t *testing.T) {
	original := agentMetadataFixture()
	clone := original.Clone()
	clone.Agents[0].Aliases[0] = "changed"
	clone.Agents[0].UA[0] = "changed/"
	clone.Agents[0].Launch.Env["FIXTURE_URL"] = "changed"
	clone.Agents[0].Launch.Args["--mode"] = "changed"
	clone.Agents[0].Launch.Plain[0] = "changed"
	clone.Agents[0].Profile.Target = "changed"
	clone.Agents[0].Library.Skills = ".changed"
	before, _ := json.Marshal(original)
	expected, _ := json.Marshal(agentMetadataFixture())
	if string(before) != string(expected) {
		t.Fatal("cloned agent metadata mutated its installed authority")
	}
}

func TestAgentLaunchExecutableRequiresAPI123AndCleanPackagePath(t *testing.T) {
	fixture := func(minor int, executable string) Manifest {
		manifest := agentMetadataFixture()
		manifest.Contract.Version.Minor = minor
		manifest.Agents[0].Profile = nil
		manifest.Agents[0].Launch.Executable = executable
		return manifest
	}

	valid := fixture(AgentLaunchExecutableAPIMinor, "bin/launcher")
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid packaged launch rejected: %v", err)
	}
	if cloned := valid.Clone(); cloned.Agents[0].Launch == nil || cloned.Agents[0].Launch.Executable != "bin/launcher" {
		t.Fatalf("Clone dropped launch executable: %+v", cloned.Agents[0].Launch)
	}
	if public := valid.Public(); public.Agents[0].Launch == nil || public.Agents[0].Launch.Executable != "bin/launcher" {
		t.Fatalf("Public dropped launch executable: %+v", public.Agents[0].Launch)
	}
	if err := fixture(AgentLaunchExecutableAPIMinor-1, "bin/launcher").Validate(); err == nil {
		t.Fatal("packaged executable accepted before SDK API 1.23")
	}
	oldHost := FullContract()
	oldHost.Version = APIVersion{Major: 1, Minor: AgentLaunchExecutableAPIMinor - 1}
	if err := oldHost.Check(valid.Contract); err == nil {
		t.Fatal("API 1.22 host accepted an API 1.23 packaged launch manifest")
	}

	pathOnly := fixture(AgentLaunchExecutableAPIMinor-1, "")
	if err := pathOnly.Validate(); err != nil {
		t.Fatalf("existing API 1.22 PATH-only launch manifest broke: %v", err)
	}
	raw, err := json.Marshal(pathOnly.Agents[0].Launch)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "executable") {
		t.Fatalf("empty executable polluted serialized launch JSON: %s", raw)
	}

	profiled := fixture(AgentLaunchExecutableAPIMinor, "bin/launcher")
	profiled.Agents[0].Profile = &AgentProfile{Target: "fixture-base"}
	if err := profiled.Validate(); err == nil {
		t.Fatal("packaged executable targeted an existing agent profile before SDK API 1.24")
	}
	profiled.Contract.Version.Minor = AgentProfileExecutableAPIMinor
	if err := profiled.Validate(); err != nil {
		t.Fatalf("valid packaged agent profile rejected: %v", err)
	}
	oldHost.Version.Minor = AgentLaunchExecutableAPIMinor
	if err := oldHost.Check(profiled.Contract); err == nil {
		t.Fatal("API 1.23 host accepted an API 1.24 packaged agent profile")
	}

	for _, bad := range []string{".", "..", "/usr/bin/agent", "../escape", "bin/../launcher", `bin\launcher`, "bin/launcher?arg=1", "bin/launcher\n", ManifestFile} {
		if err := fixture(AgentLaunchExecutableAPIMinor, bad).Validate(); err == nil {
			t.Fatalf("invalid packaged executable %q accepted", bad)
		}
	}
}
