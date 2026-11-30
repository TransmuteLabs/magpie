// Focused witness for Agent Details preload gates and single loading state.
// Uses the actual renderer in internal/gui/assets with held module and settings
// responses to observe real button transitions, preload timing, and height.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");
const { agentRow } = require("./reader.cjs");

const assets = process.env.MAGPIE_ASSETS || path.resolve(__dirname, "../assets");
const row = (id) => `.row.agent[data-id="${id}"]`;
const link = (page, id) => page.locator(row(id) + " .ag-link");
const withModels = (a) => ({ ...a, models: { shown: 1, listed: 1, menu: 10, by: [{ name: "Relay", icon: "generic", n: 1 }] } });

function held() {
  let release;
  const promise = new Promise((r) => { release = r; });
  return { promise, release };
}

async function openPage(t, engine, agents, holdModules = []) {
  const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: process.env.PLAYWRIGHT_CHANNEL || "chromium" }));
  const page = await browser.newPage({ viewport: { width: 1180, height: 1000 } });
  page.setDefaultTimeout(8000);
  page.setDefaultNavigationTimeout(60000);
  const errors = [];
  const requests = [];
  const settingsAsked = held();
  const settings = held();
  const modules = Object.fromEntries(holdModules.map((name) => [name, { asked: held(), release: held() }]));
  t.after(async () => {
    settings.release();
    for (const m of Object.values(modules)) m.release.release();
    await browser.close();
  });
  page.on("pageerror", (e) => errors.push(e.message));
  await page.addInitScript(() => {
    const animate = Element.prototype.animate;
    window.detailSlides = [];
    Element.prototype.animate = function (...args) {
      const run = animate.apply(this, args);
      if (this.classList.contains("ag-exp")) {
        run.pause();
        window.detailSlides.push(run);
      }
      return run;
    };
  });
  await page.route("**/*", async (route) => {
    const url = new URL(route.request().url());
    const json = (data) => route.fulfill({ json: data });
    if (url.pathname.endsWith(".js")) requests.push(url.pathname);
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: 'window.bootPrefs={lang:"en",theme:"light",web:false};' });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json({ agents, profiles: [], settings: { lang: "en", theme: "light", plainNames: true, agentSuffix: {} } });
    if (url.pathname === "/api/settings") {
      settingsAsked.release();
      await settings.promise;
      return json({ lang: "en", theme: "light", tray: "panel", compactAt: 200000, codexAgentsV1: true, plainNames: true, agentSuffix: {}, visionModels: [], imageGenModels: [], workbuddyCheckins: [], lanURLs: [], titleModels: [], redactWords: [] });
    }
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname === "/api/groups") return json({ groups: [], models: [] });
    if (url.pathname === "/api/providers") return json({ providers: [], presets: [], excluded: [], gateway: { running: true, window: true } });
    if (url.pathname.startsWith("/api/")) return json({});
    const modName = url.pathname.slice(1).replace(/\.js$/, "");
    if (modules[modName]) {
      modules[modName].asked.release();
      await modules[modName].release.promise;
    }
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    try { await route.fulfill({ body: await fs.readFile(file), contentType }); }
    catch { await route.fulfill({ status: 404, body: "" }); }
  });
  await page.goto("http://magpie.test/?view=agents");
  await link(page, agents[0].id).waitFor();
  return { page, errors, requests, settingsAsked, settings, modules };
}

async function watchButton(page, id) {
  await page.evaluate((selector) => {
    const btn = document.querySelector(selector);
    const log = { busyEnter: 0, busyExit: 0, disabledEnter: 0, disabledExit: 0 };
    const obs = new MutationObserver((records) => {
      for (const r of records) {
        if (r.attributeName === "aria-busy") {
          if (r.oldValue === "true") log.busyExit++; else log.busyEnter++;
        }
        if (r.attributeName === "disabled") {
          if (r.oldValue !== null) log.disabledExit++; else log.disabledEnter++;
        }
      }
    });
    obs.observe(btn, { attributes: true, attributeOldValue: true, attributeFilter: ["aria-busy", "disabled"] });
    window.__detailsWatch = { log, stop: () => obs.disconnect() };
  }, row(id) + " .ag-link");
}

async function readWatch(page) {
  return page.evaluate(() => {
    const pending = window.__detailsWatch;
    window.__detailsWatch.stop();
    return pending.log;
  });
}

async function slideEndsWhole(page, id) {
  await page.waitForFunction(() => detailSlides.length > 0);
  const heights = await page.evaluate(async (selector) => {
    const run = detailSlides.at(-1);
    const box = document.querySelector(selector);
    await run.ready;
    run.currentTime = run.effect.getTiming().duration - 1;
    const before = box.getBoundingClientRect().height;
    run.finish();
    await run.finished;
    await new Promise(requestAnimationFrame);
    return [before, box.getBoundingClientRect().height];
  }, row(id));
  assert(Math.abs(heights[1] - heights[0]) < 1, `Details height jumped after open: ${heights.join(" -> ")}`);
  return heights[1];
}

async function finishSlides(page) {
  await page.evaluate(async () => {
    for (const run of detailSlides) {
      if (run.playState !== "finished") {
        const ended = new Promise((resolve) => run.addEventListener("finish", resolve, { once: true }));
        run.finish();
        await ended;
      }
      await run.finished;
    }
  });
}

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(`${engine}: cold Details click shows one continuous loading state across settings and lazy controls`, async (t) => {
    const codex = withModels(agentRow("codex", "Codex"));
    const f = await openPage(t, engine, [codex], ["agentcompact", "agentwindow", "agentsuffix"]);
    const { page } = f;
    await watchButton(page, "codex");

    await link(page, "codex").click();
    await Promise.all([f.settingsAsked.promise, f.modules.agentcompact.asked.promise]);
    assert.equal(await page.locator(row("codex") + " .ag-exp").count(), 0);
    assert.equal(await link(page, "codex").getAttribute("aria-busy"), "true");

    // Releasing agentcompact.js while settings are still held starts secondary modules immediately.
    f.modules.agentcompact.release.release();
    const overlap = await Promise.race([
      Promise.all([f.modules.agentwindow.asked.promise, f.modules.agentsuffix.asked.promise]).then(() => "overlapped"),
      new Promise((r) => setTimeout(() => r("blocked-on-settings"), 300)),
    ]);
    assert.equal(await page.locator(row("codex") + " .ag-exp").count(), 0);
    assert.equal(await link(page, "codex").getAttribute("aria-busy"), "true");

    // Finishing settings while secondary controls remain pending keeps the same loading state active.
    f.settings.release();
    await Promise.all([f.modules.agentwindow.asked.promise, f.modules.agentsuffix.asked.promise]);
    await page.waitForTimeout(50);
    assert.equal(await link(page, "codex").getAttribute("aria-busy"), "true");
    assert.equal(await link(page, "codex").isDisabled(), true);

    f.modules.agentwindow.release.release();
    f.modules.agentsuffix.release.release();
    await page.locator(row("codex") + " .agent-window").waitFor();
    await page.locator(row("codex") + " .ag-suffix").waitFor();
    await slideEndsWhole(page, "codex");

    const log = await readWatch(page);
    assert.deepEqual(
      { overlap, busyEnter: log.busyEnter, busyExit: log.busyExit, disabledEnter: log.disabledEnter, disabledExit: log.disabledExit },
      { overlap: "overlapped", busyEnter: 1, busyExit: 1, disabledEnter: 1, disabledExit: 1 },
      `expected a single loading cycle, got ${JSON.stringify(log)}`,
    );
    assert.deepEqual(f.errors, []);
  });

  test(`${engine}: models-only agent without agentPrefsOf preloads agentsuffix.js before opening`, async (t) => {
    const modelsOnly = { ...withModels(agentRow("opencode", "OpenCode")), fields: [] };
    const f = await openPage(t, engine, [modelsOnly], ["agentcompact", "agentsuffix"]);
    const { page } = f;
    f.settings.release();
    await watchButton(page, "opencode");

    await link(page, "opencode").click();
    await f.modules.agentcompact.asked.promise;
    f.modules.agentcompact.release.release();
    await f.modules.agentsuffix.asked.promise;
    assert.equal(await page.locator(row("opencode") + " .ag-exp").count(), 0, "sheet must wait for agentsuffix.js before measuring");
    assert.equal(await link(page, "opencode").getAttribute("aria-busy"), "true");

    f.modules.agentsuffix.release.release();
    await page.locator(row("opencode") + " .ag-suffix").waitFor();
    await slideEndsWhole(page, "opencode");

    const log = await readWatch(page);
    assert.equal(log.busyEnter, 1);
    assert.equal(log.busyExit, 1);
    assert.deepEqual(f.errors, []);
  });

  test(`${engine}: agent without models does not preload agentsuffix.js`, async (t) => {
    const codexNoModels = agentRow("codex", "Codex");
    const f = await openPage(t, engine, [codexNoModels]);
    const { page } = f;
    f.settings.release();

    await link(page, "codex").click();
    await page.locator(row("codex") + " .agent-compact").waitFor();
    await slideEndsWhole(page, "codex");

    assert.equal(f.requests.includes("/agentsuffix.js"), false, `unexpected agentsuffix.js preload: ${f.requests.join(", ")}`);
    assert.deepEqual(f.errors, []);
  });

  test(`${engine}: rapid double-click, superseding click, and navigation away stay consistent`, async (t) => {
    const codex = agentRow("codex", "Codex");
    const opencode = { ...withModels(agentRow("opencode", "OpenCode")), fields: [] };
    const goose = agentRow("goose", "Goose");
    const f = await openPage(t, engine, [codex, opencode, goose], ["agentcompact", "agentwindow", "agentsuffix"]);
    const { page } = f;
    f.settings.release();
    await watchButton(page, "codex");

    // Double-click during cold load: second click hits the disabled button and does not break single-cycle open.
    const codexBox = await link(page, "codex").boundingBox();
    await link(page, "codex").click();
    await f.modules.agentcompact.asked.promise;
    await page.mouse.click(codexBox.x + codexBox.width / 2, codexBox.y + codexBox.height / 2);
    f.modules.agentcompact.release.release();
    await f.modules.agentwindow.asked.promise;
    f.modules.agentwindow.release.release();
    await page.locator(row("codex") + " .agent-window").waitFor();
    await slideEndsWhole(page, "codex");
    const codexLog = await readWatch(page);
    assert.equal(codexLog.busyEnter, 1);
    assert.equal(codexLog.busyExit, 1);

    // Warm collapse and warm double-click re-open stay clean.
    await link(page, "codex").click();
    await finishSlides(page);
    await page.locator(row("codex") + " .ag-exp").waitFor({ state: "detached" });
    await page.evaluate(() => {
      const btn = document.querySelector('.row.agent[data-id="codex"] .ag-link');
      btn.click();
      btn.click();
    });
    await page.locator(row("codex") + " .ag-exp").waitFor({ state: "attached" });
    await slideEndsWhole(page, "codex");
    await page.locator(row("codex") + " .ag-exp").waitFor({ state: "visible" });
    assert.equal(await link(page, "codex").getAttribute("aria-expanded"), "true");

    // Click opencode (holds agentsuffix.js), then supersede with goose before agentsuffix.js resolves.
    const opencodeButton = await link(page, "opencode").elementHandle();
    await link(page, "opencode").click();
    await f.modules.agentsuffix.asked.promise;
    assert.equal(await page.locator(row("opencode") + " .ag-exp").count(), 0);
    const slidesBeforeGoose = await page.evaluate(() => detailSlides.length);
    await link(page, "goose").click();
    await page.waitForFunction((n) => detailSlides.length > n, slidesBeforeGoose);
    await finishSlides(page);
    await page.locator(row("goose") + " .agent-window").waitFor({ state: "attached" });
    await slideEndsWhole(page, "goose");
    assert.equal(await link(page, "goose").getAttribute("aria-expanded"), "true");

    f.modules.agentsuffix.release.release();
    await page.waitForFunction((btn) => !btn.disabled && !btn.hasAttribute("aria-busy"), opencodeButton);
    assert.equal(await page.locator(row("opencode") + " .ag-exp").count(), 0);
    assert.equal(await link(page, "goose").getAttribute("aria-expanded"), "true");
    assert.deepEqual(f.errors, []);
  });

  test(`${engine}: navigating away while agentsuffix.js loads does not open a hidden row`, async (t) => {
    const codex = agentRow("codex", "Codex");
    const opencode = { ...withModels(agentRow("opencode", "OpenCode")), fields: [] };
    const f = await openPage(t, engine, [codex, opencode], ["agentsuffix"]);
    const { page } = f;
    f.settings.release();

    await link(page, "opencode").click();
    await f.modules.agentsuffix.asked.promise;
    assert.equal(await link(page, "opencode").getAttribute("aria-busy"), "true");
    await page.locator('#nav button[data-view="providers"]').click();
    await page.locator("#view-providers").waitFor();
    f.modules.agentsuffix.release.release();
    await page.waitForFunction(() => {
      const btn = document.querySelector('.row.agent[data-id="opencode"] .ag-link');
      return !btn.disabled && !btn.hasAttribute("aria-busy");
    });
    assert.equal(await page.locator(row("opencode") + " .ag-exp").count(), 0);
    assert.deepEqual(f.errors, []);
  });
}
