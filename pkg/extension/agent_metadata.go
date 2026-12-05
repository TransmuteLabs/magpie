package extension

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

type AgentLaunch struct {
	Executable       string            `json:"executable,omitempty"`
	ManagedProfile   bool              `json:"managedProfile,omitempty"`
	ExternalRegistry bool              `json:"externalRegistry,omitempty"`
	DisconnectArgs   []string          `json:"disconnectArgs,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Args             map[string]string `json:"args,omitempty"`
	Model            string            `json:"model,omitempty"`
	Plain            []string          `json:"plain,omitempty"`
}

type AgentProfile struct {
	Target string `json:"target"`
}

type AgentLibrary struct {
	Instructions string `json:"instructions,omitempty"`
	MCP          string `json:"mcp,omitempty"`
	MCPFormat    string `json:"mcpFormat,omitempty"`
	Skills       string `json:"skills,omitempty"`
}

type AgentLibraryTarget struct {
	Instructions string
	Override     string
	MCP          string
	MCPFormat    string
	Skills       string
	Settings     string
}

func (library AgentLibrary) Resolve(home string) AgentLibraryTarget {
	at := func(name string) string {
		if name == "" {
			return ""
		}
		return filepath.Join(home, filepath.FromSlash(name))
	}
	return AgentLibraryTarget{
		Instructions: at(library.Instructions),
		MCP:          at(library.MCP),
		MCPFormat:    library.MCPFormat,
		Skills:       at(library.Skills),
	}
}

func (agent AgentDescriptor) Clone() AgentDescriptor {
	agent.ConfigFiles = slices.Clone(agent.ConfigFiles)
	agent.Fields = slices.Clone(agent.Fields)
	agent.Aliases = slices.Clone(agent.Aliases)
	agent.UA = slices.Clone(agent.UA)
	if agent.Launch != nil {
		launch := *agent.Launch
		launch.Env, launch.Args = maps.Clone(launch.Env), maps.Clone(launch.Args)
		launch.Plain = slices.Clone(launch.Plain)
		launch.DisconnectArgs = slices.Clone(launch.DisconnectArgs)
		agent.Launch = &launch
	}
	if agent.Profile != nil {
		profile := *agent.Profile
		agent.Profile = &profile
	}
	if agent.Library != nil {
		library := *agent.Library
		agent.Library = &library
	}
	if agent.Portal != nil {
		portal := *agent.Portal
		agent.Portal = &portal
	}
	return agent
}

func agentMetadata(manifest Manifest, agent AgentDescriptor) error {
	if err := validateAgentPortal(manifest, agent); err != nil {
		return err
	}
	extended := agent.Aliases != nil || agent.UA != nil || agent.Launch != nil || agent.Profile != nil || agent.Library != nil
	if extended && manifest.Contract.Version.Minor < 5 {
		return errors.New("extended agent metadata requires SDK API 1.5")
	}
	if len(agent.Aliases) > 64 || len(agent.UA) > 64 {
		return errors.New("agent identity metadata exceeds descriptor limits")
	}
	seen := map[string]bool{agent.ID: true}
	for _, alias := range agent.Aliases {
		if !validID(alias) || seen[alias] {
			return errors.New("invalid or duplicate agent alias")
		}
		seen[alias] = true
	}
	seen = map[string]bool{}
	for _, prefix := range agent.UA {
		key := strings.ToLower(prefix)
		if prefix == "" || len(prefix) > 256 || strings.TrimSpace(prefix) != prefix ||
			strings.ContainsFunc(prefix, unicode.IsControl) || seen[key] {
			return errors.New("invalid or duplicate agent user-agent prefix")
		}
		seen[key] = true
	}
	if agent.Profile != nil && (!validID(agent.Profile.Target) || agent.Profile.Target == agent.ID ||
		agent.Profile.Target == "magpie" || agent.Launch == nil && len(agent.ConfigFiles) == 0) {
		return errors.New("agent profile requires a distinct existing agent target")
	}
	if agent.Launch != nil {
		launch := agent.Launch
		if launch.Executable != "" {
			if manifest.Contract.Version.Minor < AgentLaunchExecutableAPIMinor {
				return errors.New("packaged agent executable requires SDK API 1.23")
			}
			if agent.Profile != nil && manifest.Contract.Version.Minor < AgentProfileExecutableAPIMinor {
				return errors.New("packaged agent profile executable requires SDK API 1.24")
			}
			if !validPackagePath(launch.Executable) || launch.Executable == ManifestFile {
				return errors.New("invalid packaged agent executable path")
			}
		}
		if launch.ManagedProfile && (launch.Executable == "" || len(agent.ConfigFiles) != 0 ||
			len(agent.Fields) != 0 || len(launch.Plain) != 0 || len(launch.Args) != 0 || launch.Model != "") {
			return errors.New("managed agent profile requires a packaged launch without config files, fields or arguments")
		}
		if launch.ExternalRegistry && (manifest.Contract.Version.Minor < AgentExternalRegistryAPIMinor ||
			launch.Executable == "" || launch.ManagedProfile || len(agent.ConfigFiles) != 1 ||
			agent.Profile != nil || len(agent.Fields) != 0 || len(launch.Plain) != 0) {
			return errors.New("external registry requires one config file and a dedicated packaged launch (SDK 1.25)")
		}
		if len(launch.DisconnectArgs) > 0 && (!launch.ExternalRegistry || len(launch.DisconnectArgs) > 16) {
			return errors.New("disconnect arguments require an external registry launcher")
		}
		for _, arg := range launch.DisconnectArgs {
			if arg == "" || !agentLaunchText(arg) {
				return errors.New("invalid external registry disconnect argument")
			}
		}
		if agent.Bin == "" && agent.Profile == nil || len(launch.Env) > 64 || len(launch.Args) > 64 ||
			len(launch.Plain) > 64 || launch.Model != "" && !agentFlag(launch.Model) {
			return errors.New("invalid agent launch declaration")
		}
		if launch.Model != "" && !slices.ContainsFunc(agent.Fields, func(field AgentField) bool { return field.Key == "model" }) {
			return errors.New("agent launch model flag requires a declared model field")
		}
		for key, value := range launch.Env {
			if !agentEnvName(key) || !agentLaunchText(value) ||
				strings.Contains(value, "{config}") && len(agent.ConfigFiles) == 0 && agent.Profile == nil ||
				launch.ManagedProfile && (strings.EqualFold(key, "MAGPIE_AGENT_PROFILE") || strings.Contains(value, "{key}")) {
				return errors.New("invalid agent launch environment")
			}
		}
		for key, value := range launch.Args {
			if !agentFlag(key) || !agentLaunchText(value) ||
				strings.Contains(value, "{config}") && len(agent.ConfigFiles) == 0 && agent.Profile == nil {
				return errors.New("invalid agent launch argument")
			}
		}
		seen := map[string]bool{}
		for _, value := range launch.Plain {
			if value == "" || len(value) > 128 || strings.ContainsAny(value, "*?[](){}$;|&<>`'\"\\") ||
				strings.ContainsFunc(value, func(char rune) bool { return unicode.IsSpace(char) || unicode.IsControl(char) }) || seen[value] {
				return errors.New("invalid or duplicate plain agent argument")
			}
			seen[value] = true
		}
	}
	if agent.Library != nil {
		library := agent.Library
		if library.Instructions == "" && library.MCP == "" && library.Skills == "" {
			return errors.New("agent library target must declare a location")
		}
		for _, location := range []string{library.Instructions, library.MCP, library.Skills} {
			if location != "" && !validHomePath(location) {
				return errors.New("agent library locations must be home-relative paths")
			}
		}
		if (library.MCP == "") != (library.MCPFormat == "") || library.MCPFormat != "" && !agentMCPFormat(library.MCPFormat) {
			return errors.New("agent MCP library target requires a format and location")
		}
	}
	return nil
}

func agentMCPFormat(value string) bool {
	switch value {
	case "alma", "antigravity", "claude", "cline", "codex", "commandcode", "copilot", "crush", "cursor",
		"devin", "freehand", "gemini", "goose", "grok", "hermes", "kimi", "omp", "opencode", "zed":
		return true
	}
	return false
}

func agentFlag(value string) bool {
	if len(value) < 2 || len(value) > 128 || value[0] != '-' {
		return false
	}
	for _, char := range value[1:] {
		if char != '-' && char != '_' && (char < 'a' || char > 'z') &&
			(char < 'A' || char > 'Z') && (char < '0' || char > '9') {
			return false
		}
	}
	return value != "--"
}

func agentEnvName(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for index, char := range value {
		if char != '_' && (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(index == 0 || char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func agentLaunchText(value string) bool {
	return len(value) <= 8192 && !strings.ContainsFunc(value, unicode.IsControl)
}
