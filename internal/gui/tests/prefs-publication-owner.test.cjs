const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");
const { test: register } = require("node:test");
let activeTest;
const test = (name, run) => register(name, { timeout: 5000 }, async (testContext) => {
  activeTest = testContext;
  await run(testContext);
});

const source = fs.readFileSync(process.env.MAGPIE_PREFS_APP || path.resolve(__dirname, "../assets/app.js"), "utf8");
const plain = (value) => JSON.parse(JSON.stringify(value));
const initial = { theme: "light", lang: "en", contextCap: 128000, contextCapAll: true, busyLoad: 0 };
const deferred = () => {
  let resolve;
  const promise = new Promise((done) => { resolve = done; });
  return { promise, resolve };
};

function fixture() {
  let settings = plain(initial);
  let draws = 0;
  const posts = [], reads = [], dispatches = [], notices = [], holds = new Map(), errors = new Map(), acknowledgments = new Set(), ackPayloads = new Map();
  const reply = (value, status = 200) => ({
    ok: status === 200, status, statusText: "fixture",
    headers: { get: () => null },
    text: async () => JSON.stringify(value),
  });
  const sandbox = {
    web: false, readsSame: () => false, sameReads: new Map(), readTags: new WeakMap(),
    skelHold: async () => {}, noteAccounts: () => {}, t: (value) => value,
    setTimeout, clearTimeout, AbortController, Object, Map, Set, WeakMap,
    prefs: plain(initial), state: { settings: plain(initial) }, prefsKeep: (value) => value,
    applyPrefs: () => false, renderAgents: () => {}, renderSettings: () => { draws++; },
    fontList: [], window: {}, applyFeatures: () => {}, syncView: null,
    status: (message, kind) => notices.push({ message, kind }),
    fetch: async (url, options) => {
      assert.match(url, /^api\//);
      const endpoint = url.slice("api/".length);
      const body = options.body === undefined ? undefined : JSON.parse(options.body);
      dispatches.push({
        endpoint, ownerReady: vm.runInContext("typeof prefRequests !== 'undefined'", context),
        active: vm.runInContext("typeof prefRequests === 'undefined' ? 0 : prefRequests.size", context),
        wrapperBusy: vm.runInContext("prefsBusy", context),
      });
      if (options.signal?.aborted) throw options.signal.reason;
      let value;
      if (body !== undefined) {
        posts.push({ endpoint, body });
        if (endpoint === "settings/context-cap") {
          delete settings.contextCap;
          if (body.at) settings.contextCap = body.at;
        } else if (endpoint === "settings/context-cap-mode") {
          delete settings.contextCapAll;
          if (body.all) settings.contextCapAll = body.all;
        } else if (endpoint === "settings/busy-load") settings.busyLoad = body.at;
        else if (endpoint === "settings/codex-auto-reset") {
          settings.codexAutoReset = body.on ? [body.user.toLowerCase()] : [];
          settings.codexAutoResetOnly = body.on && body.when ? { [body.user.toLowerCase()]: body.when } : {};
        } else if (endpoint === "settings/agent-compact-pct") {
          const next = { ...(settings.agentCompactPcts || {}) };
          if (body.pct) next[body.agent] = body.pct;
          else delete next[body.agent];
          settings.agentCompactPcts = next;
        } else if (endpoint === "settings/codex-reset-days") {
          settings.codexResetDaysLeast = body.least;
          settings.codexResetDaysMost = body.most;
        } else if (endpoint === "settings/codex-reset-wait") settings.codexResetWait = body.hours;
        else if (endpoint === "settings/alert-channels") {
          if ("discordWebhook" in body) settings.discordSet = Boolean(body.discordWebhook);
        } else if (endpoint === "settings/codex-agents-v1") {
          settings.codexAgentsV1 = Boolean(body.on);
          if (body.on) settings.notice = "fixture uses multi-agent v2";
          else delete settings.notice;
        } else if (endpoint === "settings") settings = { ...settings, ...body };
        else if (endpoint === "agents/arrange") {
          settings.agentOrder = body.order;
          settings.agentsHidden = body.hidden;
          settings.agentsShown = body.shown;
        } else if (endpoint === "agents/here") settings.agentsHere = body.on ? [body.agent] : [];
        else if (endpoint === "usage/arrange") settings.usageOrder = body.order;
        else if (endpoint === "plugin-pages/arrange") settings.pluginPageOrder = body.order;
        else if (endpoint === "settings/archive") settings.requestArchiveLocal = Boolean(body.on);
        else if (endpoint === "sessions/reads") settings.sessionReads = { all: Boolean(body.all), agents: body.agents || {} };
        else if (endpoint === "settings/https" && "on" in body) settings.https = Boolean(body.on);
        else if (endpoint === "settings/agent-telemetry" && "off" in body) settings.agentTelemetryOff = Boolean(body.off);
        else if (endpoint === "settings/lan" && "on" in body) settings.lan = Boolean(body.on);
        else if (endpoint === "settings/mtls/issue" && body.name) settings.mtlsCerts = [...(settings.mtlsCerts || []), { name: body.name }];
        else if (endpoint === "settings/port" && "port" in body) settings.port = body.port;
        else if (endpoint === "settings/search-keys" && body.vendor) settings.searchKeyEdits = (settings.searchKeyEdits || 0) + 1;
        else if (endpoint === "settings/claude-cache" && !body.agent) settings.claudeCache = [{ knob: body.knob, value: body.value }];
        else if (endpoint === "settings/claude-attribution" && !body.agent) settings.claudeAttribution = body.on ? "on" : "off";
        value = plain(settings);
        if (endpoint === "settings/agent-telemetry") value.refused = "fixture agent refused";
        if (endpoint === "settings/mtls/issue") value.mtlsSaved = "~/Downloads/fixture";
        if (endpoint === "settings/lan") value.rekeyed = "fixture rekey refused";
        if (endpoint === "settings/port") value = { settings: value, port: { moved: ["synthetic-agent"], error: "fixture port diagnostic" } };
        if (endpoint === "settings/search-keys") value = { settings: value, added: 2, had: 1 };
        if (endpoint === "settings/https") value = { on: Boolean(settings.https), saved: "fixture cert" };
        if (endpoint === "settings/claude-cache" && body.agent) value = { claudeCache: [{ knob: body.knob, value: body.value }], claudeAttribution: "off" };
        if (endpoint === "settings/claude-attribution" && body.agent) value = { claudeCache: [], claudeAttribution: body.on ? "on" : "off" };
        if (endpoint === "web-page") value = { on: false, port: 45678 };
        if (endpoint === "settings/archive") value = { on: Boolean(body.on), local: true, maxMB: 20 };
        if (endpoint === "sessions/reads") value = { conversations: false };
        if (ackPayloads.has(endpoint)) value = plain(ackPayloads.get(endpoint));
        else if (acknowledgments.has(endpoint)) value = { saved: true };
      } else {
        assert.equal(endpoint, "settings");
        reads.push(plain(settings));
        value = plain(settings);
      }
      const failure = errors.get(`${options.method} ${endpoint}`) || errors.get(endpoint);
      if (failure) return reply({ error: failure }, 500);
      if (holds.has(endpoint)) {
        const hold = holds.get(endpoint);
        hold.requested.resolve();
        const canceled = deferred();
        const onAbort = () => canceled.resolve();
        options.signal?.addEventListener("abort", onAbort, { once: true });
        await Promise.race([hold.release.promise, canceled.promise]);
        options.signal?.removeEventListener("abort", onAbort);
        if (options.signal?.aborted) throw options.signal.reason;
      }
      return reply(value);
    },
  };
  const context = vm.createContext(sandbox);
  const start = source.includes("const prefSettingsRoutes") ? source.indexOf("const prefSettingsRoutes") : source.indexOf("async function api(");
  const end = source.indexOf("// notJSON", start);
  const ownerStart = source.indexOf("let prefsWrites =");
  const ownerEnd = source.indexOf("// PROV_PREFS:", ownerStart);
  vm.runInContext(source.slice(start, end) + "\n" + source.slice(ownerStart, ownerEnd), context);
  const statusStart = source.indexOf("function statusErr(e)");
  const statusEnd = source.indexOf("function status(msg", statusStart);
  vm.runInContext(source.slice(statusStart, statusEnd), context);
  const saveStart = source.indexOf("let prefsBase =");
  const saveEnd = source.indexOf("// ---------- header / footer", saveStart);
  vm.runInContext(source.slice(saveStart, saveEnd), context);
  const loadStart = source.indexOf("async function loadSettings()");
  const loadEnd = source.indexOf("// Writes of the settings", loadStart);
  vm.runInContext(source.slice(loadStart, loadEnd), context);
  const pending = new Set();
  const evaluate = (text) => {
    const result = vm.runInContext(text, context);
    if (result?.then) {
      pending.add(result);
      result.then(() => pending.delete(result), () => pending.delete(result));
    }
    return result;
  };
  activeTest.after(async () => {
    for (const held of holds.values()) held.release.resolve();
    holds.clear();
    await Promise.allSettled([...pending]);
  });
  return {
    posts, reads, errors, acknowledgments, ackPayloads, notices, dispatches, sandbox, evaluate,
    current: () => plain(settings),
    draws: () => draws,
    set: (next) => { settings = plain(next); },
    hold: (endpoint) => {
      const hold = { requested: deferred(), release: deferred() };
      holds.set(endpoint, hold);
      return {
        requested: hold.requested.promise,
        release: () => { holds.delete(endpoint); hold.release.resolve(); },
      };
    },
    write: (endpoint, body, wrapped = true, signal) => {
      sandbox.testEndpoint = endpoint;
      sandbox.testBody = body;
      sandbox.testSignal = signal;
      return evaluate(wrapped
        ? 'writingPrefs(api(testEndpoint, testBody, undefined, testSignal)).then((next) => { prefs = state.settings = next; return next; })'
        : 'api(testEndpoint, testBody, undefined, testSignal).then((next) => { prefs = state.settings = next; return next; })');
    },
  };
}

test("the first API write has an authority owner before fetch and before its writingPrefs wrapper", async () => {
  const f = fixture();
  await f.write("settings/context-cap", { at: 0 });
  assert.deepEqual(f.dispatches[0], {
    endpoint: "settings/context-cap", ownerReady: true, active: 1, wrapperBusy: 0,
  });
  assert.equal(f.reads.length, 0);
});

test("writingPrefs preserves arbitrary queued-promise results without treating them as Settings", async () => {
  const f = fixture();
  assert.equal(await f.evaluate("writingPrefs(Promise.resolve())"), undefined);
  assert.deepEqual(plain(await f.evaluate('writingPrefs(Promise.resolve({ on: false, values: [] }))')), { on: false, values: [] });
  assert.equal(f.evaluate("prefsBusy"), 0);
  assert.equal(f.posts.length, 0);
  assert.equal(f.reads.length, 0);
});

test("a late full-settings sibling preserves acknowledged zero and false", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const first = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  await f.write("settings/context-cap", { at: 0 });
  await f.write("settings/context-cap-mode", { all: false });
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  held.release();
  await first;
  assert.equal(f.sandbox.prefs.contextCap, undefined, "late snapshot cannot restore acknowledged cap");
  assert.equal(f.sandbox.prefs.contextCapAll, undefined, "late snapshot cannot restore acknowledged mode");
  assert.equal(f.sandbox.prefs.busyLoad, 50);
  assert.equal(f.posts.length, 3, "accepted mutations are never replayed");
});

test("serial full-settings auto-reset returns arrays, objects and cleared restrictions without authority GET", async () => {
  const f = fixture();
  const on = await f.write("settings/codex-auto-reset", { user: "Me@example.com", on: true, when: "week" });
  assert.deepEqual(plain(on.codexAutoReset), ["me@example.com"]);
  assert.deepEqual(plain(on.codexAutoResetOnly), { "me@example.com": "week" });
  const off = await f.write("settings/codex-auto-reset", { user: "Me@example.com", on: false });
  assert.deepEqual(plain(off.codexAutoReset), []);
  assert.deepEqual(plain(off.codexAutoResetOnly), {});
  assert.equal(f.reads.length, 0);
});

test("queued whole-settings publication and an independent held sibling do not deadlock or restore cap", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const first = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  await f.evaluate('savePrefs({ lang: "zh" })');
  assert.equal(f.sandbox.prefs.lang, "zh");
  await f.write("settings/context-cap", { at: 0 });
  held.release();
  await first;
  assert.equal(f.sandbox.prefs.lang, "zh");
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.evaluate("prefsBusy"), 0);
});

test("full-settings direct wallpaper publication shares authority with wrapped callers", async () => {
  const f = fixture(), held = f.hold("appearance/wallpaper");
  const first = f.write("appearance/wallpaper", { data: "synthetic" }, false);
  await held.requested;
  await f.write("settings/context-cap", { at: 0 });
  held.release();
  await first;
  assert.equal(f.sandbox.prefs.contextCap, undefined);
});

for (const endpoint of ["settings/port", "settings/search-keys"]) {
  test(`overlap preserves ${endpoint} operation envelope`, async () => {
    const f = fixture(), held = f.hold(endpoint);
    const pending = f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, {}))`);
    await held.requested;
    await f.write("settings/context-cap", { at: 0 });
    held.release();
    const result = plain(await pending);
    assert.ok(result.settings, "operation envelope must retain its Settings snapshot");
    assert.equal(result.settings.contextCap, undefined);
    if (endpoint.endsWith("port")) assert.deepEqual(result.port, { moved: ["synthetic-agent"], error: "fixture port diagnostic" });
    else assert.deepEqual({ added: result.added, had: result.had }, { added: 2, had: 1 });
  });
}

for (const [endpoint, expected] of [
  ["settings/https", { on: false, saved: "fixture cert" }],
  ["web-page", { on: false, port: 45678 }],
  ["sessions/reads", { conversations: false }],
]) {
  test(`${endpoint} remains its original nonsettings result`, async () => {
    const f = fixture();
    const held = f.hold("settings/context-cap");
    const pending = f.write("settings/context-cap", { at: 0 });
    await held.requested;
    const result = await f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, {}))`);
    assert.deepEqual(plain(result), expected);
    held.release();
    await pending;
  });
}

test("authority-read failure after success never publishes stale data or repeats a mutation", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const pending = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  await f.write("settings/context-cap", { at: 0 });
  f.errors.set("settings", "fixture authority unavailable");
  held.release();
  await assert.rejects(pending, (error) => error.saved === true && /fixture authority unavailable/.test(error.message));
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.current().contextCap, undefined);
  assert.equal(f.posts.length, 2);
  assert.equal(f.evaluate("prefsBusy"), 0);
});

test("a save acknowledgment reloads the enriched Settings through its owner", async () => {
  const f = fixture();
  f.acknowledgments.add("settings");
  await f.evaluate('savePrefs({ theme: "dark" })');
  assert.equal(f.sandbox.prefs.theme, "dark");
  assert.equal(f.sandbox.prefs.contextCap, initial.contextCap);
  assert.deepEqual(f.notices, [{ message: "Saved", kind: "ok" }]);
  assert.equal(f.posts.length, 1);
  assert.equal(f.reads.length, 1);
});

test("a saved change survives a failed Settings reload and the next whole-form save", async () => {
  const f = fixture();
  f.acknowledgments.add("settings");
  f.errors.set("GET settings", "fixture authority unavailable");
  await f.evaluate('savePrefs({ theme: "dark" })');
  assert.equal(f.current().theme, "dark");
  assert.equal(f.sandbox.prefs.theme, "light");
  assert.deepEqual(f.notices, [{ message: "Saved · fixture authority unavailable", kind: "warn" }]);
  assert.equal(f.posts.length, 1);
  assert.equal(f.reads.length, 1);
  f.errors.delete("GET settings");
  f.acknowledgments.delete("settings");
  await f.evaluate('savePrefs({ lang: "de" })');
  assert.equal(f.posts.length, 2);
  assert.equal(f.reads.length, 2);
  assert.equal(f.posts[1].body.theme, "dark");
  assert.equal(f.sandbox.prefs.theme, "dark");
  assert.equal(f.sandbox.prefs.lang, "de");
});

test("an invalidated authority read cannot overwrite a newer acknowledged write", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const pending = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  await f.write("settings/context-cap", { at: 272000 });
  const reading = f.hold("settings");
  const before = f.reads.length;
  held.release();
  await new Promise(setImmediate);
  assert.ok(f.reads.length > before, "late full response requests authority before delivery");
  await reading.requested;
  const newer = f.write("settings/context-cap", { at: 0 });
  reading.release();
  const [olderResult] = await Promise.all([pending, newer]);
  assert.equal(olderResult.contextCap, undefined, "invalidated authority must not be delivered as an older success");
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.posts.length, 3);
});

test("direct API delivery rejects invalidated authority before any wrapper can repair it", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const pending = f.write("settings/busy-load", { at: 50 }, false);
  await held.requested;
  await f.write("settings/context-cap", { at: 272000 }, false);
  const reading = f.hold("settings");
  held.release();
  await reading.requested;
  const newer = f.write("settings/context-cap", { at: 0 }, false);
  reading.release();
  const [olderResult] = await Promise.all([pending, newer]);
  assert.equal(olderResult.contextCap, undefined, "direct API result must be current before delivery");
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.posts.length, 3);
});

test("same-key reversed delivery follows durable state rather than last-issued or last-returned snapshot", async () => {
  const f = fixture(), held = f.hold("settings/context-cap");
  const pending = f.write("settings/context-cap", { at: 272000 });
  await held.requested;
  const current = f.current();
  delete current.contextCap;
  f.set(current);
  await f.write("settings/context-cap-mode", { all: false });
  held.release();
  await pending;
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.sandbox.prefs.contextCapAll, undefined);
  assert.equal(f.posts.length, 2);
});

test("delivery rechecks a wrapped API result held before writingPrefs returns", async () => {
  const f = fixture(), gate = deferred();
  f.sandbox.deliveryGate = gate.promise;
  const pending = f.evaluate('writingPrefs(api("settings/busy-load", { at: 50 }).then(async (next) => { await deliveryGate; return next; })).then((next) => { prefs = state.settings = next; return next; })');
  await new Promise(setImmediate);
  await f.write("settings/context-cap", { at: 0 });
  gate.resolve();
  await pending;
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.posts.length, 2);
});

test("a late Codex V1 response uses the current Settings warning", async () => {
  const f = fixture(), held = f.hold("settings/codex-agents-v1");
  const enabled = f.write("settings/codex-agents-v1", { on: true });
  await held.requested;
  held.release();
  const disabled = f.write("settings/codex-agents-v1", { on: false });
  await disabled;
  const result = await enabled;
  assert.equal(result.codexAgentsV1, false);
  assert.equal(result.notice, undefined);
  assert.equal(f.sandbox.prefs.notice, undefined);
});

for (const [endpoint, key, expected] of [
  ["settings/agent-telemetry", "refused", "fixture agent refused"],
  ["settings/mtls/issue", "mtlsSaved", "~/Downloads/fixture"],
  ["settings/lan", "rekeyed", "fixture rekey refused"],
]) {
  test(`overlap retains ${key} operation side effect diagnostic`, async () => {
    const f = fixture(), held = f.hold(endpoint);
    const pending = f.write(endpoint, {});
    await held.requested;
    await f.write("settings/context-cap", { at: 0 });
    held.release();
    const result = await pending;
    assert.equal(result.contextCap, undefined);
    assert.equal(result[key], expected);
    const other = await f.write("settings/context-cap-mode", { all: false });
    assert.equal(Object.hasOwn(other, key), false, "operation diagnostic must not leak to a different result");
  });
}

test("canceling one accepted authority read releases it without canceling or replaying its sibling", async () => {
  const f = fixture(), held = f.hold("settings/busy-load"), controller = new AbortController();
  const pending = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  const reading = f.hold("settings");
  const canceled = f.write("settings/context-cap", { at: 0 }, true, controller.signal);
  await new Promise(setImmediate);
  assert.ok(f.reads.length > 0, "accepted overlap requests authority before cancellation");
  await reading.requested;
  controller.abort(new Error("fixture caller canceled"));
  await assert.rejects(canceled, (error) => error.saved === true && error.message === "fixture caller canceled");
  reading.release();
  held.release();
  await pending;
  assert.equal(f.sandbox.prefs.contextCap, undefined);
  assert.equal(f.posts.length, 2);
  assert.equal(f.evaluate("prefsBusy"), 0);
});

test("the real loadSettings fence retains a direct wallpaper write even without a writingPrefs wrapper", async () => {
  const f = fixture(), held = f.hold("appearance/wallpaper");
  const pending = f.write("appearance/wallpaper", { data: "synthetic" }, false);
  await held.requested;
  assert.equal(f.evaluate("prefsBusy"), 0);
  await f.evaluate("loadSettings()");
  assert.equal(f.draws(), 0, "an active direct settings mutation fences the ordinary settings redraw");
  held.release();
  await pending;
});

for (const [endpoint, body, key] of [
  ["agents/arrange", { order: ["codex"], hidden: [], shown: ["codex"] }, "agentOrder"],
  ["agents/here", { agent: "codex", on: true }, "agentsHere"],
  ["usage/arrange", { order: ["codex"] }, "usageOrder"],
  ["plugin-pages/arrange", { order: ["fixture"] }, "pluginPageOrder"],
]) {
  test(`a delayed blind receipt observes the typed ${endpoint} owner without adding a failing read to that owner`, async () => {
    const f = fixture(), gate = deferred();
    f.sandbox.deliveryGate = gate.promise;
    const pending = f.evaluate('writingPrefs(api("settings/busy-load", { at: 50 }).then(async (next) => { await deliveryGate; return next; })).then((next) => { prefs = state.settings = next; return next; })');
    await new Promise(setImmediate);
    f.sandbox.typedEndpoint = endpoint;
    f.sandbox.typedBody = body;
    f.sandbox.typedKey = key;
    f.errors.set("settings", "fixture authority read must not run for typed owner");
    await f.evaluate('api(typedEndpoint, typedBody).then((next) => { state.settings = { ...state.settings, [typedKey]: next[typedKey] }; })');
    assert.deepEqual(plain(f.sandbox.state.settings[key]), f.current()[key]);
    assert.equal(f.reads.length, 0, "typed owner's accepted write keeps its existing publication/error contract");
    f.errors.delete("settings");
    gate.resolve();
    await pending;
    assert.deepEqual(plain(f.sandbox.state.settings[key] ?? null), f.current()[key], "blind snapshot must not erase an acknowledged typed mutation");
    assert.equal(f.posts.length, 2);
  });
}

test("an accepted typed owner cannot send an older held full response back over its owned fields", async () => {
  const f = fixture(), held = f.hold("settings/busy-load");
  const pending = f.write("settings/busy-load", { at: 50 });
  await held.requested;
  await f.evaluate('api("agents/arrange", { order: ["codex"], hidden: [], shown: [] }).then((next) => { state.settings = { ...state.settings, agentOrder: next.agentOrder }; })');
  held.release();
  await pending;
  assert.deepEqual(plain(f.sandbox.state.settings.agentOrder ?? null), ["codex"]);
  assert.equal(f.posts.length, 2);
});

test("failed delivery authority never rolls back an already published typed owner or replays a POST", async () => {
  const f = fixture(), gate = deferred();
  f.sandbox.deliveryGate = gate.promise;
  const pending = f.evaluate('writingPrefs(api("settings/busy-load", { at: 50 }).then(async (next) => { await deliveryGate; return next; })).then((next) => { prefs = state.settings = next; return next; })');
  await new Promise(setImmediate);
  await f.evaluate('api("agents/arrange", { order: ["codex"], hidden: [], shown: [] }).then((next) => { state.settings = { ...state.settings, agentOrder: next.agentOrder }; })');
  f.errors.set("settings", "fixture delivery authority unavailable");
  gate.resolve();
  await assert.rejects(pending, (error) => error.saved === true && error.message === "fixture delivery authority unavailable");
  assert.deepEqual(plain(f.sandbox.state.settings.agentOrder), ["codex"]);
  assert.equal(f.posts.length, 2);
  assert.equal(f.evaluate("prefsBusy"), 0);
});

test("a typed POST failure retains its original error and does not read authority or replay", async () => {
  const f = fixture();
  f.errors.set("agents/arrange", "fixture arrangement rejected");
  await assert.rejects(f.evaluate('api("agents/arrange", { order: [], hidden: [], shown: [] })'), (error) =>
    !error.saved && error.message === "fixture arrangement rejected");
  assert.equal(f.reads.length, 0);
  assert.equal(f.posts.length, 1);
  assert.equal(f.evaluate("prefsBusy"), 0);
});

for (const [endpoint, body, check] of [
  ["settings/agent-compact-pct", { agent: "codex", pct: 85 }, (got) => assert.equal(got.agentCompactPcts?.codex, 85)],
  ["settings/codex-reset-days", { least: 2, most: 10 }, (got) => {
    assert.equal(got.codexResetDaysLeast, 2);
    assert.equal(got.codexResetDaysMost, 10);
  }],
  ["settings/codex-reset-wait", { hours: 12 }, (got) => assert.equal(got.codexResetWait, 12)],
  ["settings/alert-channels", { discordWebhook: "https://discord.com/api/webhooks/1/fixture" }, (got) => assert.equal(got.discordSet, true)],
]) {
  test(`late ${endpoint} reconciles overlapping Settings writes`, async () => {
    const f = fixture(), held = f.hold(endpoint);
    const first = f.write(endpoint, body);
    await held.requested;
    await f.write("settings/context-cap", { at: 0 });
    held.release();
    const result = await first;
    assert.equal(result.contextCap, undefined, "late specialized snapshot must not restore cleared contextCap");
    assert.equal(f.sandbox.prefs.contextCap, undefined);
    check(result);
    assert.equal(f.posts.length, 2);
  });

  test(`${endpoint} save acknowledgment reloads authoritative Settings`, async () => {
    const f = fixture();
    f.acknowledgments.add(endpoint);
    const result = await f.write(endpoint, body);
    assert.equal(result.saved, undefined, "acknowledgment must reload full Settings instead of publishing {saved:true}");
    assert.equal(result.contextCap, initial.contextCap);
    check(result);
    assert.equal(f.posts.length, 1);
    assert.equal(f.reads.length, 1);
  });
}

for (const [endpoint, body, expectedReply, checkField] of [
  ["settings/archive", { on: true }, { on: true, local: true, maxMB: 20 }, (got) => assert.equal(got.requestArchiveLocal, true)],
  ["settings/https", { on: true }, { on: true, saved: "fixture cert" }, (got) => assert.equal(got.https, true)],
  ["sessions/reads", { all: true, agents: { codex: true } }, { conversations: false }, (got) => assert.deepEqual(plain(got.sessionReads), { all: true, agents: { codex: true } })],
]) {
  test(`owned ${endpoint} keeps its nonsettings reply and invalidates an overlapping full Settings write`, async () => {
    const f = fixture(), held = f.hold("settings/busy-load");
    const pending = f.write("settings/busy-load", { at: 50 });
    await held.requested;
    f.errors.set("settings", "owned route must not issue an authority GET");
    const reply = await f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, ${JSON.stringify(body)}))`);
    assert.deepEqual(plain(reply), expectedReply);
    assert.equal(f.reads.length, 0);
    f.errors.delete("settings");
    held.release();
    const full = await pending;
    checkField(full);
    checkField(f.sandbox.prefs);
    assert.equal(f.reads.length, 1);
    assert.equal(f.posts.length, 2);
  });
}

for (const [label, endpoint, body, ack, key, expected, checkPersisted] of [
  ["agent-telemetry with refusal", "settings/agent-telemetry", { off: true }, { saved: true, refused: "fixture agent refused" }, "refused", "fixture agent refused", (got) => assert.equal(got.agentTelemetryOff, true)],
  ["agent-telemetry without refusal", "settings/agent-telemetry", { off: true }, { saved: true }, "refused", undefined, (got) => assert.equal(got.agentTelemetryOff, true)],
  ["lan with rekeyed", "settings/lan", { on: true }, { saved: true, rekeyed: "fixture rekey refused" }, "rekeyed", "fixture rekey refused", (got) => assert.equal(got.lan, true)],
  ["mtls/issue with mtlsSaved", "settings/mtls/issue", { name: "phone" }, { saved: true, mtlsSaved: "~/Downloads/magpie-phone" }, "mtlsSaved", "~/Downloads/magpie-phone", (got) => assert.deepEqual(plain(got.mtlsCerts), [{ name: "phone" }])],
]) {
  test(`specialized full acknowledgment for ${label} reloads authoritative Settings without leaking saved or diagnostic`, async () => {
    const f = fixture();
    f.ackPayloads.set(endpoint, ack);
    const result = await f.write(endpoint, body);
    assert.equal(Object.hasOwn(result, "saved"), false, "reloaded full snapshot must not carry saved");
    assert.equal(result.contextCap, initial.contextCap);
    checkPersisted(result);
    if (expected === undefined) assert.equal(Object.hasOwn(result, key), false);
    else assert.equal(result[key], expected);
    const snap = f.evaluate("prefSnapshot");
    assert.equal(Object.hasOwn(snap, "saved"), false);
    assert.equal(Object.hasOwn(snap, key), false);
    const next = await f.write("settings/context-cap-mode", { all: false });
    assert.equal(Object.hasOwn(next, "saved"), false);
    assert.equal(Object.hasOwn(next, key), false);
    assert.equal(f.posts.length, 2);
    assert.equal(f.reads.length, 1);
  });

  test(`specialized full acknowledgment for ${label} preserves saved error and prefNeedsRead when GET fails`, async () => {
    const f = fixture();
    await f.write("settings/busy-load", { at: 25 });
    f.ackPayloads.set(endpoint, ack);
    f.errors.set("GET settings", "fixture authority unavailable");
    await assert.rejects(f.write(endpoint, body), (error) =>
      error.saved === true && error.message === "fixture authority unavailable");
    assert.equal(f.evaluate("prefNeedsRead"), true);
    assert.equal(f.evaluate("prefSnapshot.busyLoad"), 25);
    assert.equal(Object.hasOwn(f.evaluate("prefSnapshot"), "saved"), false);
    assert.equal(Object.hasOwn(f.evaluate("prefSnapshot"), key), false);
    assert.equal(f.posts.length, 2);
    assert.equal(f.reads.length, 1);
  });
}

for (const [endpoint, body, ack, checkEnvelope, checkPersisted] of [
  [
    "settings/port",
    { port: 3425 },
    { saved: true, port: { port: 3425, moved: ["synthetic-agent"], error: "fixture port diagnostic" } },
    (got) => assert.deepEqual(got.port, { port: 3425, moved: ["synthetic-agent"], error: "fixture port diagnostic" }),
    (got) => assert.equal(got.port, 3425),
  ],
  [
    "settings/search-keys",
    { vendor: "tavily", add: "tvly-a" },
    { saved: true, added: 2, had: 1 },
    (got) => assert.deepEqual({ added: got.added, had: got.had }, { added: 2, had: 1 }),
    (got) => assert.equal(got.searchKeyEdits, 1),
  ],
]) {
  test(`specialized envelope acknowledgment for ${endpoint} reloads settings and strips saved`, async () => {
    const f = fixture();
    f.ackPayloads.set(endpoint, ack);
    const result = plain(await f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, ${JSON.stringify(body)}))`));
    assert.equal(Object.hasOwn(result, "saved"), false, "envelope ack must strip saved after reloading settings");
    assert.ok(result.settings, "envelope ack must attach authoritative settings");
    assert.equal(Object.hasOwn(result.settings, "saved"), false);
    assert.equal(result.settings.contextCap, initial.contextCap);
    checkPersisted(result.settings);
    checkEnvelope(result);
    assert.equal(f.evaluate("prefSnapshot.contextCap"), initial.contextCap);
    assert.equal(f.posts.length, 1);
    assert.equal(f.reads.length, 1);
  });

  test(`overlapped envelope acknowledgment for ${endpoint} delivers current settings and retains envelope metadata`, async () => {
    const f = fixture(), held = f.hold(endpoint);
    f.ackPayloads.set(endpoint, ack);
    const pending = f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, ${JSON.stringify(body)}))`);
    await held.requested;
    await f.write("settings/context-cap", { at: 0 });
    held.release();
    const result = plain(await pending);
    assert.equal(Object.hasOwn(result, "saved"), false);
    assert.ok(result.settings);
    assert.equal(result.settings.contextCap, undefined);
    checkPersisted(result.settings);
    checkEnvelope(result);
    assert.equal(f.posts.length, 2);
    // Each completion advances the settings generation. The first read
    // precedes the held acknowledgment and cannot stand in for its read.
    assert.equal(f.reads.length, 2);
  });

  test(`failed authority GET after ${endpoint} envelope acknowledgment marks saved and keeps prefSnapshot intact`, async () => {
    const f = fixture();
    await f.write("settings/busy-load", { at: 25 });
    f.ackPayloads.set(endpoint, ack);
    f.errors.set("GET settings", "fixture envelope authority unavailable");
    await assert.rejects(
      f.evaluate(`writingPrefs(api(${JSON.stringify(endpoint)}, ${JSON.stringify(body)}))`),
      (error) => error.saved === true && error.message === "fixture envelope authority unavailable",
    );
    assert.equal(f.evaluate("prefNeedsRead"), true);
    assert.equal(f.evaluate("prefSnapshot.busyLoad"), 25);
    assert.equal(f.posts.length, 2);
    assert.equal(f.reads.length, 1);
  });
}

for (const [endpoint, wslBody, hostBody, checkWsl, checkHost] of [
  [
    "settings/claude-cache",
    { agent: "claude@wsl:Ubuntu", knob: "cache_ttl", value: "1h" },
    { knob: "cache_ttl", value: "5m" },
    (got) => assert.deepEqual(plain(got), { claudeCache: [{ knob: "cache_ttl", value: "1h" }], claudeAttribution: "off" }),
    (got) => assert.deepEqual(plain(got.claudeCache), [{ knob: "cache_ttl", value: "5m" }]),
  ],
  [
    "settings/claude-attribution",
    { agent: "claude@wsl:Ubuntu", on: true },
    { on: false },
    (got) => assert.deepEqual(plain(got), { claudeCache: [], claudeAttribution: "on" }),
    (got) => assert.equal(got.claudeAttribution, "off"),
  ],
]) {
  test(`remote WSL ${endpoint} keeps claudeOptionsJSON outside host Settings ownership`, async () => {
    const f = fixture();
    await f.write("settings/busy-load", { at: 40 });
    const held = f.hold("settings/context-cap");
    const hostPending = f.write("settings/context-cap", { at: 0 });
    await held.requested;
    const remote = await f.evaluate(`api(${JSON.stringify(endpoint)}, ${JSON.stringify(wslBody)})`);
    checkWsl(remote);
    assert.equal(f.evaluate("prefSnapshot.busyLoad"), 40);
    held.release();
    const hostResult = await hostPending;
    assert.equal(hostResult.contextCap, undefined);
    assert.equal(f.reads.length, 0);
    assert.equal(f.posts.length, 3);
  });

  test(`host ${endpoint} participates in full Settings ownership and reloads on acknowledgment`, async () => {
    const f = fixture();
    f.acknowledgments.add(endpoint);
    const result = await f.write(endpoint, hostBody);
    assert.equal(Object.hasOwn(result, "saved"), false);
    checkHost(result);
    assert.equal(f.reads.length, 1);
    assert.equal(f.posts.length, 1);
  });
}

test("statusErr, statusTErr and settingsErr render saved warnings separately from ordinary errors", async () => {
  const f = fixture();
  f.evaluate('statusErr({ message: "refresh failed", saved: true })');
  f.evaluate('statusErr({ message: "rejected" })');
  f.evaluate('statusTErr({ message: "authority busy", saved: true })');
  f.evaluate('settingsErr({ message: "catalog moved", saved: true })');
  assert.deepEqual(f.notices, [
    { message: "Saved · refresh failed", kind: "warn" },
    { message: "rejected", kind: "err" },
    { message: "Saved · authority busy", kind: "warn" },
    { message: "Saved · catalog moved", kind: "warn" },
  ]);
  assert.equal(f.draws(), 1);
});
