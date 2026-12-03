import assert from "node:assert/strict";
import { test } from "node:test";
import { publicManifest, validateManifest, validateAgentBindingSnapshot, validateAgentBindingChange } from "../index.js";

function fixture() {
  return {
    schema: 1, id: "fixture-agent", version: "1.0.0", runtime: "exec", entry: "worker",
    contract: { version: { major: 1, minor: 5 }, capabilities: ["agent-wiring"] },
    agents: [{
      id: "native-profile", name: "Native profile", bin: "fixture-editor",
      fields: [{ key: "model", label: "Model" }],
      aliases: ["native-profile-cli"], ua: ["fixture-agent/"],
      launch: { env: { FIXTURE_URL: "{url}" }, args: { "--mode": "native" }, model: "--model", plain: ["login"] },
      profile: { target: "fixture-base" },
      library: { instructions: ".fixture/AGENTS.md", mcp: ".fixture/mcp.json", mcpFormat: "claude", skills: ".fixture/skills" },
    }],
  };
}

test("agent metadata requires API 1.5 and snapshots nested declarations", () => {
  const value = fixture();
  const frozen = validateManifest(value);
  value.agents[0].launch.env.FIXTURE_URL = "changed";
  value.agents[0].profile.target = "changed";
  value.agents[0].aliases[0] = "changed";
  assert.equal(frozen.agents[0].launch.env.FIXTURE_URL, "{url}");
  assert.equal(frozen.agents[0].profile.target, "fixture-base");
  assert.equal(frozen.agents[0].aliases[0], "native-profile-cli");
  const legacy = fixture();
  legacy.contract.version.minor = 4;
  assert.throws(() => validateManifest(legacy));
  legacy.agents = [{ id: "editor", name: "Editor" }];
  assert.doesNotThrow(() => validateManifest(legacy));
});

test("agent metadata accepts the FreeHand MCP format", () => {
  const manifest = fixture();
  const library = manifest.agents[0].library;
  library.mcp = ".freehand/config.json";
  library.mcpFormat = "freehand";
  assert.equal(validateManifest(manifest).agents[0].library.mcpFormat, "freehand");
  library.mcpFormat = "unknown-format";
  assert.throws(() => validateManifest(manifest));
});

test("agent binding snapshots retain uint64 string precision and deny scope/value overrides", () => {
  const manifest = fixture(), descriptor = manifest.agents[0];
  const before = { target: descriptor.profile.target, revision: "18446744073709551615", connected: true, values: { model: "magpie/model" } };
  assert.doesNotThrow(() => validateAgentBindingSnapshot(manifest, descriptor, before));
  const change = { revision: before.revision, connected: true, values: { model: "magpie/next" } };
  assert.doesNotThrow(() => validateAgentBindingChange(manifest, descriptor, before, "set", change));
  for (const value of [
    { ...before, target: "another" },
    { ...before, revision: "01" },
    { ...before, revision: "18446744073709551616" },
    { ...before, values: { credentials: "not a field" } },
    { ...before, values: null },
  ]) assert.throws(() => validateAgentBindingSnapshot(manifest, descriptor, value));
  assert.throws(() => validateAgentBindingChange(manifest, descriptor, before, "set", { ...change, revision: "0" }));
  assert.throws(() => validateAgentBindingChange(manifest, descriptor, before, "set", { ...change, target: "another" }));
  assert.throws(() => validateAgentBindingChange(manifest, descriptor, before, "set", { ...change, values: null }));
  assert.throws(() => validateAgentBindingChange(manifest, descriptor, before, "set", { ...change, values: {} }));
});

test("agent metadata rejects identity collisions, invalid launch and escaping library paths", () => {
  for (const change of [
    value => { value.agents[0].profile.target = "native-profile"; },
    value => { value.agents[0].aliases = ["same", "same"]; },
    value => { value.agents.push({ id: "native-profile-cli", name: "Another" }); },
    value => { value.agents[0].launch.env["BAD-NAME"] = "x"; },
    value => { value.agents[0].launch.model = "--model;command"; },
    value => { value.agents[0].launch.plain = ["*"]; },
    value => { value.agents[0].library.skills = "../outside"; },
  ]) {
    const value = fixture();
    change(value);
    assert.throws(() => validateManifest(value));
  }
});

test("agent environment config placeholder requires a declared config source", () => {
  const value = fixture();
  delete value.agents[0].profile;
  delete value.agents[0].configFiles;
  value.agents[0].launch.env.CONFIG = "{config}";
  assert.throws(() => validateManifest(value));
  const file = structuredClone(value);
  file.agents[0].configFiles = ["config with spaces.json"];
  assert.doesNotThrow(() => validateManifest(file));
  const profile = structuredClone(value);
  profile.agents[0].profile = { target: "base" };
  assert.doesNotThrow(() => validateManifest(profile));
});

test("agent packaged executable requires API 1.23 and a clean package path", () => {
  const packaged = (minor, executable) => {
    const value = fixture();
    value.contract.version.minor = minor;
    delete value.agents[0].profile;
    if (executable !== undefined) value.agents[0].launch.executable = executable;
    return value;
  };
  const valid = validateManifest(packaged(23, "bin/launcher"));
  assert.equal(valid.agents[0].launch.executable, "bin/launcher");
  assert.equal(publicManifest(valid).agents[0].launch.executable, "bin/launcher");
  assert.throws(() => validateManifest(packaged(22, "bin/launcher")));
  assert.doesNotThrow(() => validateManifest(packaged(22, undefined)));
  assert.doesNotThrow(() => validateManifest(packaged(22, "")));
  const profiled = packaged(23, "bin/launcher");
  profiled.agents[0].profile = { target: "fixture-base" };
  assert.throws(() => validateManifest(profiled));
  profiled.contract.version.minor = 24;
  assert.doesNotThrow(() => validateManifest(profiled));
  for (const bad of [".", "..", "/usr/bin/agent", "../escape", "bin/../launcher", "bin\\launcher", "bin/launcher?arg=1", "bin/launcher\n", "magpie-plugin.json", 123]) {
    assert.throws(() => validateManifest(packaged(23, bad)));
  }
});

test("a managed profile keeps launch arguments and credentials host-owned", () => {
  const candidate = fixture();
  candidate.contract.version.minor = 23;
  candidate.agents = [{
    id: "desktop", name: "Desktop", bin: "desktop",
    launch: { executable: "bin/launcher", managedProfile: true },
  }];
  assert.doesNotThrow(() => validateManifest(candidate));
  for (const change of [
    { executable: undefined }, { managedProfile: "true" }, { args: { "--mode": "own" } },
    { env: { magpie_agent_profile: "/other/profile" } }, { env: { KEY: "{key}" } },
  ]) {
    const bad = structuredClone(candidate);
    Object.assign(bad.agents[0].launch, change);
    assert.throws(() => validateManifest(bad));
  }
});

test("external registry launch requires API 1.25, one config file and bounded disconnect arguments", () => {
  const candidate = {
    ...fixture(),
    contract: { version: { major: 1, minor: 25 }, capabilities: ["agent-wiring"] },
    agents: [{
      id: "desktop", name: "Desktop", bin: "desktop",
      configFiles: [".desktop/registry.json"],
      launch: {
        executable: "bin/launcher",
        externalRegistry: true,
        disconnectArgs: ["--disconnect", "{config}"],
        env: { AGENT_URL: "{url}", AGENT_KEY: "{key}", AGENT_CONFIG: "{config}" },
        args: { "--mode": "registry" },
      },
    }],
  };
  const valid = validateManifest(candidate);
  candidate.agents[0].launch.disconnectArgs[0] = "changed";
  assert.equal(valid.agents[0].launch.externalRegistry, true);
  assert.deepEqual(valid.agents[0].launch.disconnectArgs, ["--disconnect", "{config}"]);
  assert.equal(publicManifest(valid).agents[0].launch.externalRegistry, true);
  assert.deepEqual(publicManifest(valid).agents[0].launch.disconnectArgs, ["--disconnect", "{config}"]);

  const maxArgs = structuredClone(valid);
  maxArgs.agents[0].launch.disconnectArgs = Array.from({ length: 16 }, (_, index) => `--arg-${index}`);
  assert.doesNotThrow(() => validateManifest(maxArgs));

  const legacy = structuredClone(valid);
  legacy.contract.version.minor = 24;
  legacy.agents[0].launch.externalRegistry = false;
  legacy.agents[0].launch.disconnectArgs = [];
  assert.doesNotThrow(() => validateManifest(legacy));

  for (const alter of [
    value => { value.contract.version.minor = 24; },
    value => { delete value.agents[0].launch.executable; },
    value => { value.agents[0].launch.externalRegistry = "true"; },
    value => { value.agents[0].launch.managedProfile = true; },
    value => { value.agents[0].configFiles = []; },
    value => { value.agents[0].configFiles = [".desktop/a.json", ".desktop/b.json"]; },
    value => { value.agents[0].profile = { target: "fixture-base" }; },
    value => { value.agents[0].fields = [{ key: "model", label: "Model" }]; },
    value => { value.agents[0].launch.plain = ["run"]; },
    value => { delete value.agents[0].bin; },
    value => { value.agents[0].launch.externalRegistry = false; },
    value => { value.agents[0].launch.disconnectArgs = "--disconnect"; },
    value => { value.agents[0].launch.disconnectArgs = Array.from({ length: 17 }, (_, index) => `--arg-${index}`); },
    value => { value.agents[0].launch.disconnectArgs = [""]; },
    value => { value.agents[0].launch.disconnectArgs = [123]; },
    value => { value.agents[0].launch.disconnectArgs = ["--flag\n"]; },
    value => { value.agents[0].launch.disconnectArgs = ["a".repeat(8193)]; },
  ]) {
    const bad = structuredClone(valid);
    alter(bad);
    assert.throws(() => validateManifest(bad));
  }
});
