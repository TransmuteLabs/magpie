// Run with Node's test runner and Playwright on the module path; see README.md.
// Typing a source path into Skills (source), Subagents (sasource), or Claude
// plugins (plsource) must survive background redraws (Glance -> full /api/library
// and /api/library/native), preserving value and caret and sending one probe on
// submit, while keeping existing submit/Escape/Cancel/install reset semantics.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = process.env.MAGPIE_ASSETS_DIR || path.resolve(__dirname, "../assets");
const HOME = "/Users/drafttest";

function deferred() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}

function baseLib(state) {
  return {
    dir: `${HOME}/.magpie/library`,
    backups: `${HOME}/.magpie/backups`,
    home: HOME,
    hubNote: `rev-${state.rev}`,
    agents: [
      {
        id: "claude",
        name: "Claude Code",
        icon: "",
        skills: `${HOME}/.claude/skills`,
        mcp: `${HOME}/.claude.json`,
        projectSkills: ".claude/skills",
      },
    ],
    instructions: { agents: [] },
    servers: [],
    skills: [],
    foundServers: [],
    foundSkills: [],
    newSkills: [],
    problems: [],
    hooks: [],
    hookAgents: [],
    subagents: [],
    subagentAgents: [{ id: "claude", dir: `${HOME}/.claude/agents`, skills: true, mcp: true }],
    subagentModels: [],
    plugins: [],
    claudeInstalled: state.claudeInstalled || [],
    projects: state.projects || [],
    checkDue: false,
  };
}

function createState(overrides = {}) {
  return {
    rev: 0,
    glanceReads: 0,
    fullReads: 0,
    nativeReads: 0,
    fullArrived: deferred(),
    fullGate: deferred(),
    fullFinished: deferred(),
    nativeArrived: deferred(),
    nativeGate: deferred(),
    nativeFinished: deferred(),
    nativePayload: [],
    probePosts: [],
    installPosts: [],
    blockedForeign: 0,
    ...overrides,
  };
}

function server(state) {
  return async (route) => {
    const req = route.request();
    const url = new URL(req.url());
    const json = (data) => route.fulfill({ json: data });
    if (url.host !== "magpie.test") {
      state.blockedForeign++;
      return route.abort();
    }
    if (url.pathname === "/boot.js") {
      return route.fulfill({ contentType: "text/javascript", body: 'window.bootPrefs = {lang:"en",theme:"light",web:true};' });
    }
    if (url.pathname === "/wails/runtime.js") {
      return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    }
    if (url.pathname === "/api/state") {
      return json({ agents: [], profiles: [], settings: { lang: "en", theme: "light" } });
    }
    if (url.pathname === "/api/davsync") {
      return json({ on: false });
    }
    if (url.pathname === "/api/library") {
      if (url.searchParams.get("glance") === "1") {
        state.glanceReads++;
        return json({ ...baseLib(state), partial: true });
      }
      state.fullReads++;
      if (state.fullReads === 1) {
        state.fullArrived.resolve();
        await state.fullGate.promise;
        await json(baseLib(state));
        state.fullFinished.resolve();
        return;
      }
      return json(baseLib(state));
    }
    if (url.pathname === "/api/library/native") {
      state.nativeReads++;
      if (state.nativeReads === 1) {
        state.nativeArrived.resolve();
        await state.nativeGate.promise;
        await json(state.nativePayload);
        state.nativeFinished.resolve();
        return;
      }
      return json(state.nativePayload);
    }
    if (url.pathname === "/api/library/skills/probe" && req.method() === "POST") {
      const body = req.postDataJSON();
      state.probePosts.push({ endpoint: "skills/probe", body });
      return json({
        source: body.source,
        kind: "folder",
        candidates: [{ path: "demo-skill", name: "demo-skill", description: "Demo skill", have: false }],
      });
    }
    if (url.pathname === "/api/library/subagents/probe" && req.method() === "POST") {
      const body = req.postDataJSON();
      state.probePosts.push({ endpoint: "subagents/probe", body });
      return json({
        source: body.source,
        kind: "folder",
        candidates: [{ path: "reviewer.md", name: "reviewer", description: "Demo reviewer" }],
      });
    }
    if (url.pathname === "/api/library/plugins/probe" && req.method() === "POST") {
      const body = req.postDataJSON();
      state.probePosts.push({ endpoint: "plugins/probe", body });
      return json({
        source: body.source,
        candidates: [{ name: "demo-kit", description: "Demo plugin", skills: 1, mcp: 0, hooks: 0, subagents: 0 }],
      });
    }
    if (
      (url.pathname === "/api/library/skills/install"
        || url.pathname === "/api/library/subagents/import"
        || url.pathname === "/api/library/plugins/install")
      && req.method() === "POST"
    ) {
      const body = req.postDataJSON();
      state.installPosts.push({ endpoint: url.pathname.replace("/api/library/", ""), body });
      return json({ ...baseLib(state), result: { changed: ["claude"] } });
    }
    if (url.pathname.startsWith("/api/library/market")) return json({ items: [] });
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname === "/api/groups") return json({ groups: [] });
    if (url.pathname === "/api/providers") return json({ providers: [], gateway: { running: true } });
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = {
      ".html": "text/html",
      ".js": "text/javascript",
      ".css": "text/css",
      ".svg": "image/svg+xml",
      ".png": "image/png",
    }[path.extname(file)];
    try {
      await route.fulfill({ body: await fs.readFile(file), contentType });
    } catch {
      await route.fulfill({ status: 404, body: "" });
    }
  };
}

async function openTabPage(browser, tabId, state) {
  const errors = [];
  const ctx = await browser.newContext({ viewport: { width: 1200, height: 900 }, reducedMotion: "reduce" });
  await ctx.addInitScript((tab) => {
    try { localStorage.setItem("magpie.libTab", tab); } catch {}
  }, tabId);
  const page = await ctx.newPage();
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(30000);
  page.on("pageerror", (e) => errors.push(e.message));
  await page.route("**/*", server(state));
  await page.goto("http://magpie.test/");
  await page.locator('button[data-view="library"]').click();
  await page.locator("#view-library").waitFor({ state: "visible" });
  return { ctx, page, errors };
}

async function readInputState(page, dataLib) {
  return page.evaluate((key) => {
    const el = document.querySelector(`#view-library input[data-lib="${key}"]`);
    return {
      exists: !!el,
      value: el?.value ?? null,
      focused: document.activeElement === el,
      selectionStart: el?.selectionStart ?? null,
      selectionEnd: el?.selectionEnd ?? null,
    };
  }, dataLib);
}

async function markInputNode(page, dataLib) {
  await page.evaluate((key) => {
    window.__markedInput = document.querySelector(`#view-library input[data-lib="${key}"]`);
    if (!window.__markedInput) throw new Error(`missing input[data-lib="${key}"]`);
  }, dataLib);
}

async function waitForInputReplacement(page, dataLib) {
  await page.waitForFunction((key) => {
    const cur = document.querySelector(`#view-library input[data-lib="${key}"]`);
    return !!cur && cur !== window.__markedInput;
  }, dataLib);
}

async function setDraftAndCaret(page, dataLib, draft, pos) {
  const inp = page.locator(`#view-library input[data-lib="${dataLib}"]`);
  await inp.fill(draft);
  await page.evaluate(({ key, offset }) => {
    const el = document.querySelector(`#view-library input[data-lib="${key}"]`);
    el.focus();
    el.setSelectionRange(offset, offset);
  }, { key: dataLib, offset: pos });
  assert.deepEqual(await readInputState(page, dataLib), {
    exists: true,
    value: draft,
    focused: true,
    selectionStart: pos,
    selectionEnd: pos,
  });
  return inp;
}

async function triggerQuietRedraw(page, dataLib, state) {
  state.rev++;
  await markInputNode(page, dataLib);
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await waitForInputReplacement(page, dataLib);
}

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(`${engine}: source, sasource, and plsource drafts survive redraws and preserve reset/submit semantics`, async (t) => {
    assert(["chromium", "webkit"].includes(engine), "BROWSER must be chromium or webkit");
    const launchOptions = engine === "webkit"
      ? { headless: true, timeout: 10000 }
      : (process.env.PLAYWRIGHT_CHANNEL
        ? { headless: true, channel: process.env.PLAYWRIGHT_CHANNEL, timeout: 10000 }
        : { headless: true, timeout: 10000 });
    const browser = await (engine === "webkit" ? webkit : chromium).launch(launchOptions);
    t.after(() => browser.close());

    await t.test("skills source survives Glance->full and native redraws", async () => {
      const state = createState();
      const { ctx, page, errors } = await openTabPage(browser, "skills", state);
      try {
        const view = page.locator("#view-library");
        const inp = view.locator('input[data-lib="source"]');
        await inp.waitFor({ state: "visible" });
        await view.locator(".lib-found-wait").waitFor({ state: "visible" });
        await Promise.all([state.fullArrived.promise, state.nativeArrived.promise]);

        const raw = "  /tmp/r02-skill-draft  ";
        const trimmed = "/tmp/r02-skill-draft";
        await setDraftAndCaret(page, "source", raw, 10);

        // 1. Release Glance -> full /api/library redraw.
        await markInputNode(page, "source");
        state.fullGate.resolve();
        await state.fullFinished.promise;
        await view.locator(".lib-found-wait").waitFor({ state: "detached" });
        await waitForInputReplacement(page, "source");
        assert.deepEqual(await readInputState(page, "source"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 10,
          selectionEnd: 10,
        });
        assert.equal(state.probePosts.length, 0);

        // 2. Release /api/library/native redraw.
        await markInputNode(page, "source");
        state.nativeGate.resolve();
        await state.nativeFinished.promise;
        await waitForInputReplacement(page, "source");
        assert.deepEqual(await readInputState(page, "source"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 10,
          selectionEnd: 10,
        });
        assert.equal(state.probePosts.length, 0);

        // Escape with no active probe leaves draft intact.
        await inp.press("Escape");
        assert.equal(await inp.inputValue(), raw);

        // Submit sends one trimmed probe request and updates input to trimmed source.
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        assert.deepEqual(state.probePosts, [{ endpoint: "skills/probe", body: { source: trimmed } }]);
        assert.equal(await inp.inputValue(), trimmed);

        // Clearing input to empty while probe exists must survive a background redraw.
        await inp.fill("");
        await triggerQuietRedraw(page, "source", state);
        assert.equal(await inp.inputValue(), "");

        // Editing after probe must survive a background redraw with caret preserved.
        await setDraftAndCaret(page, "source", "/tmp/r02-skill-edited", 7);
        await triggerQuietRedraw(page, "source", state);
        assert.deepEqual(await readInputState(page, "source"), {
          exists: true,
          value: "/tmp/r02-skill-edited",
          focused: true,
          selectionStart: 7,
          selectionEnd: 7,
        });

        // Escape while probe is active clears both probe panel and input.
        await inp.press("Escape");
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Cancel clears both probe panel and input.
        await inp.fill("/tmp/r02-skill-cancel");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Cancel", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Successful install clears both probe panel and input.
        await inp.fill("/tmp/r02-skill-install");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Install 1 skill", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");
        assert.equal(state.installPosts.length, 1);
        assert.equal(state.blockedForeign, 0);
        assert.deepEqual(errors, []);
      } finally {
        await ctx.close();
      }
    });

    await t.test("subagents sasource survives Glance->full and native redraws", async () => {
      const state = createState();
      const { ctx, page, errors } = await openTabPage(browser, "subagents", state);
      try {
        const view = page.locator("#view-library");
        const inp = view.locator('input[data-lib="sasource"]');
        await inp.waitFor({ state: "visible" });
        await Promise.all([state.fullArrived.promise, state.nativeArrived.promise]);

        const raw = "  /tmp/r02-subagent-draft  ";
        const trimmed = "/tmp/r02-subagent-draft";
        await setDraftAndCaret(page, "sasource", raw, 11);

        // 1. Release Glance -> full /api/library.
        state.fullGate.resolve();
        await state.fullFinished.promise;
        assert.deepEqual(await readInputState(page, "sasource"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 11,
          selectionEnd: 11,
        });

        // 2. Release /api/library/native redraw.
        await markInputNode(page, "sasource");
        state.nativeGate.resolve();
        await state.nativeFinished.promise;
        await waitForInputReplacement(page, "sasource");
        assert.deepEqual(await readInputState(page, "sasource"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 11,
          selectionEnd: 11,
        });
        assert.equal(state.probePosts.length, 0);

        // Escape with no active probe leaves draft intact.
        await inp.press("Escape");
        assert.equal(await inp.inputValue(), raw);

        // Submit sends one trimmed probe request.
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        assert.deepEqual(state.probePosts, [{ endpoint: "subagents/probe", body: { source: trimmed } }]);
        assert.equal(await inp.inputValue(), trimmed);

        // Post-probe draft survives redraw, then Escape resets to empty.
        await setDraftAndCaret(page, "sasource", "/tmp/r02-subagent-edited", 8);
        await triggerQuietRedraw(page, "sasource", state);
        assert.deepEqual(await readInputState(page, "sasource"), {
          exists: true,
          value: "/tmp/r02-subagent-edited",
          focused: true,
          selectionStart: 8,
          selectionEnd: 8,
        });
        await inp.press("Escape");
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Cancel clears both probe panel and input.
        await inp.fill("/tmp/r02-subagent-cancel");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Cancel", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Successful import clears both probe panel and input.
        await inp.fill("/tmp/r02-subagent-import");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Import 1 subagent", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");
        assert.equal(state.installPosts.length, 1);
        assert.equal(state.blockedForeign, 0);
        assert.deepEqual(errors, []);
      } finally {
        await ctx.close();
      }
    });

    await t.test("plugins plsource survives Glance->full and native redraws", async () => {
      const state = createState({
        claudeInstalled: [{ id: "demo@mp", name: "demo", scope: "user" }],
        projects: [{ dir: `${HOME}/proj`, name: "proj", claudePlugins: [] }],
        nativePayload: [{ agent: "claude", name: "demo@mp", parts: [{ kind: "skill", name: "demo-skill" }] }],
      });
      const { ctx, page, errors } = await openTabPage(browser, "plugins", state);
      try {
        const view = page.locator("#view-library");
        const inp = view.locator('input[data-lib="plsource"]');
        await inp.waitFor({ state: "visible" });
        await state.fullArrived.promise;

        // Expand the project so claudeNativeParts() starts the held /api/library/native fetch.
        await view.locator(".lib-projhead").click();
        await state.nativeArrived.promise;

        const raw = "  /tmp/r02-plugin-draft  ";
        const trimmed = "/tmp/r02-plugin-draft";
        await setDraftAndCaret(page, "plsource", raw, 9);

        // 1. Release Glance -> full /api/library.
        state.fullGate.resolve();
        await state.fullFinished.promise;
        assert.deepEqual(await readInputState(page, "plsource"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 9,
          selectionEnd: 9,
        });

        // 2. Release /api/library/native redraw.
        await markInputNode(page, "plsource");
        state.nativeGate.resolve();
        await state.nativeFinished.promise;
        await waitForInputReplacement(page, "plsource");
        assert.deepEqual(await readInputState(page, "plsource"), {
          exists: true,
          value: raw,
          focused: true,
          selectionStart: 9,
          selectionEnd: 9,
        });
        assert.equal(state.probePosts.length, 0);

        // Escape with no active probe leaves draft intact.
        await inp.press("Escape");
        assert.equal(await inp.inputValue(), raw);

        // Submit sends one trimmed probe request.
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        assert.deepEqual(state.probePosts, [{ endpoint: "plugins/probe", body: { source: trimmed } }]);
        assert.equal(await inp.inputValue(), trimmed);

        // Post-probe draft survives redraw, then Escape resets to empty.
        await setDraftAndCaret(page, "plsource", "/tmp/r02-plugin-edited", 6);
        await triggerQuietRedraw(page, "plsource", state);
        assert.deepEqual(await readInputState(page, "plsource"), {
          exists: true,
          value: "/tmp/r02-plugin-edited",
          focused: true,
          selectionStart: 6,
          selectionEnd: 6,
        });
        await inp.press("Escape");
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Cancel clears both probe panel and input.
        await inp.fill("/tmp/r02-plugin-cancel");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Cancel", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");

        // Successful install clears both probe panel and input.
        await inp.fill("/tmp/r02-plugin-install");
        await inp.press("Enter");
        await view.locator(".lib-probe .lib-pick").waitFor({ state: "visible" });
        await view.locator(".lib-probefoot").getByRole("button", { name: "Install 1 plugin", exact: true }).click();
        await view.locator(".lib-probe").waitFor({ state: "detached" });
        assert.equal(await inp.inputValue(), "");
        assert.equal(state.installPosts.length, 1);
        assert.equal(state.blockedForeign, 0);
        assert.deepEqual(errors, []);
      } finally {
        await ctx.close();
      }
    });
  });
}
