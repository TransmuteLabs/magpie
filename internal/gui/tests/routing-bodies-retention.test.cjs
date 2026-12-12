// Run with Node's test runner and Playwright on the module path; see README.md.
// Routing's Request and response preview caches (call bodies, archive
// previews and HTTP header disclosure state) belong to the single open
// disclosure while the Routing page is in sight. Closing the disclosure,
// switching to another request or leaving the Routing page drops the cached
// preview, empties its DOM and cancels any outstanding read. Both engines,
// offline faked API. Set MAGPIE_GUI_ASSETS to verify another asset tree.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");
const { reach } = require("./reader.cjs");

const assets = process.env.MAGPIE_GUI_ASSETS
  ? path.resolve(process.env.MAGPIE_GUI_ASSETS)
  : path.resolve(__dirname, "../assets");

const now = new Date();
const day = [now.getFullYear(), now.getMonth() + 1, now.getDate()].map((n) => String(n).padStart(2, "0")).join("-");
const at = (i) => new Date(now.getTime() - (i + 1) * 60e3).toISOString();
const key = { id: "deepseek", provider: "deepseek", name: "DeepSeek", kind: "provider", model: "deepseek-chat" };
const done = (id, i, extra) => ({
  id, seq: id, time: at(i), agent: "codex", kind: "prediction",
  model: "deepseek/deepseek-chat", provider: "deepseek", order: [key],
  tries: [{ id: key.id, model: "deepseek-chat", start: at(i), done: true, status: 200, ms: 900 }],
  done: true, status: 200, ms: 900, tokens: 300, served: "deepseek-chat", ...extra,
});
const routes = [
  done(101, 0),
  done(100, 1, { archive: day + "/abc100" }),
  done(99, 2),
];
const otherDay = "2026-01-20";
const otherRoute = done(100, 1, { time: otherDay + "T12:00:00Z", archive: otherDay + "/other100" });
const headers = {
  request: { "User-Agent": ["codex"] },
  upstream: [{ method: "POST", url: "https://api.deepseek.com/chat/completions", proto: "HTTP/1.1", status: 200, ms: 420,
    request: { "Content-Type": ["application/json"] }, response: { "Content-Type": ["application/json"] } }],
};
const call101 = {
  requestBody: JSON.stringify({ model: "deepseek-chat", messages: [{ role: "user", content: "REQ-101 bounded retention check" }] }),
  responseBody: JSON.stringify({ choices: [{ message: { role: "assistant", content: "RES-101 bounded retention check" } }] }),
  headers,
};
const archive100 = {
  request: { method: "POST", path: "/v1/chat/completions", headers: { "content-type": ["application/json"] },
    body: JSON.stringify({ messages: [{ role: "user", content: "REQ-100 archived retention check" }] }), size: 70 },
  response: { status: 200, headers: {},
    body: JSON.stringify({ choices: [{ message: { content: "RES-100 archived retention check" } }] }), size: 60 },
};

function serve(seen) {
  const state = {
    agents: [{ id: "codex", name: "Codex", path: "/test/config.toml", fields: [] }],
    profiles: [],
    settings: { lang: "en", theme: "light" },
  };
  return async (route) => {
    const url = new URL(route.request().url());
    const json = (data, status = 200) => route.fulfill({ json: data, status });
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: 'window.bootPrefs = {lang:"en",theme:"light",web:true};' });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json(state);
    if (url.pathname === "/api/gateway/trace") {
      if (url.searchParams.get("wait")) await new Promise((r) => setTimeout(r, 20e3));
      return json({ mine: true, now: now.toISOString(), seq: 1, totals: { requests: 0, rerouted: 0, errors: 0 }, routes: [] });
    }
    if (url.pathname === "/api/gateway/history") {
      const d = url.searchParams.get("day");
      const rows = d === otherDay ? [otherRoute] : routes;
      return json({ cut: false, days: [{ day, requests: routes.length }], routes: d ? rows : [] });
    }
    if (url.pathname === "/api/gateway/route") {
      if (url.searchParams.get("day") === otherDay && url.searchParams.get("id") === "100") return json(otherRoute);
      return json({}, 404);
    }
    if (url.pathname === "/api/gateway/call") {
      const id = url.searchParams.get("route");
      seen.calls.push(id);
      if (id === "101") return json(call101);
      return json({ error: "This request is no longer in the recent calls." }, 404);
    }
    if (url.pathname === "/api/archive") {
      seen.archives.push(`${url.searchParams.get("date")}/${url.searchParams.get("id")}`);
      return json(archive100);
    }
    if (url.pathname === "/api/groups") return json({ groups: [], models: [] });
    if (url.pathname === "/api/providers") return json({ providers: [], gateway: { running: true, url: "http://127.0.0.1:3425", archive: { on: true } } });
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname === "/api/usage") return json({ calls: 3, errors: 0, input: 900, output: 120, cache_read: 0, cache_write: 0, reasoning: 0, unpriced: 3, cost: 0, bucket: "day", series: [], agents: [], models: [], path: "~/.config/magpie/usage.jsonl" });
    if (url.pathname === "/api/sessions") return json({ sessions: [], dirs: [] });
    if (url.pathname === "/api/sessions/stats") return json({ from: "", to: "", days: [], agents: {} });
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    await route.fulfill({ body: await fs.readFile(file), contentType });
  };
}

async function openPage(engine, t, seen) {
  const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
  const context = await browser.newContext({ viewport: { width: 900, height: 900 }, reducedMotion: "reduce" });
  const page = await context.newPage();
  page.setDefaultTimeout(5000);
  page.setDefaultNavigationTimeout(60000);
  const errors = [];
  page.on("pageerror", (e) => errors.push(e.message));
  await page.route("**/*", serve(seen));
  t.after(async () => { await browser.close(); });
  const tap = async (loc) => {
    await reach(page, loc);
    const [x, y] = await loc.evaluate((e) => { const r = e.getBoundingClientRect(); return [r.left + r.width / 2, r.top + r.height / 2]; });
    await page.mouse.click(x, y);
  };
  const pick = async (i) => {
    await tap(page.locator(".rt-req").nth(i));
    await page.locator(".rt-req").nth(i).and(page.locator('[aria-pressed="true"]')).waitFor();
  };
  await page.goto("http://magpie.test/?view=routing");
  await page.locator(".rt-day").nth(1).waitFor({ state: "visible", timeout: 15000 });
  await page.locator(".rt-day").nth(1).click();
  await page.locator(".rt-req").nth(routes.length - 1).waitFor();
  return { page, errors, tap, pick };
}

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(`${engine}: closing and switching requests drop cached call bodies, archive previews and header state`, async (t) => {
    const seen = { calls: [], archives: [] };
    const { page, errors, tap, pick } = await openPage(engine, t, seen);
    const bodyBtn = page.locator(".rt-log-head .rt-bodies-b");
    const box = page.locator(".rt-bodies");

    // 1. Open route 101 bodies and expand HTTP headers, then close and reopen:
    // closing must drop the cached bodies and header disclosure state.
    await pick(0);
    await tap(bodyBtn);
    await box.locator(".call-body").nth(1).waitFor();
    assert.deepEqual(seen.calls, ["101"]);
    await tap(box.locator(".call-wire-toggle"));
    await box.locator(".call-wire-grid").waitFor();

    await tap(bodyBtn);
    await box.waitFor({ state: "hidden" });
    assert.equal(await box.evaluate((e) => e.childElementCount), 0, "closing clears rendered bodies DOM");

    await tap(bodyBtn);
    await box.locator(".call-body").nth(1).waitFor();
    assert.deepEqual(seen.calls, ["101", "101"], "closing the disclosure must drop cached call bodies instead of reusing an unbounded map");
    assert.equal(await box.locator(".call-wire-toggle").getAttribute("aria-expanded"), "false", "closing must reset HTTP headers disclosure state");
    assert.equal(await box.locator(".call-wire-grid").count(), 0);

    // 2. Open archived route 100, fetch archive, switch away to route 99, then back to route 100:
    // switching must close the disclosure and release both call-body and archive preview caches.
    await pick(1);
    await box.waitFor({ state: "hidden" });
    await tap(bodyBtn);
    const fetchArchive = box.locator(".call-archive button.text").first();
    await fetchArchive.waitFor();
    await tap(fetchArchive);
    await box.locator(".call-archive .call-body").nth(1).waitFor();
    assert.equal(seen.archives.length, 1);

    await pick(2);
    await box.waitFor({ state: "hidden" });
    assert.equal(await box.evaluate((e) => e.childElementCount), 0, "switching requests clears rendered bodies DOM");

    await pick(1);
    assert.equal(await bodyBtn.getAttribute("aria-expanded"), "false", "returning to an earlier request must not auto-reopen its closed disclosure");
    assert.equal(await box.isVisible(), false);
    assert.equal(seen.archives.length, 1);

    await tap(bodyBtn);
    await box.locator(".call-archive button.text").first().waitFor();
    assert.equal(await box.locator(".call-archive .call-details").count(), 0, "switching requests must drop cached archive preview");
    assert.equal(seen.calls.filter((id) => id === "100").length, 2, "reopening after switching must re-read /api/gateway/call");
    assert.equal(seen.archives.length, 1, "reopening an archived request must not auto-fetch the archive until asked");
    await tap(box.locator(".call-archive button.text").first());
    await box.locator(".call-archive .call-body").nth(1).waitFor();
    assert.equal(seen.archives.length, 2);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: leaving Routing drops cached bodies, archive previews and rendered DOM`, async (t) => {
    const seen = { calls: [], archives: [] };
    const { page, errors, tap, pick } = await openPage(engine, t, seen);
    const bodyBtn = page.locator(".rt-log-head .rt-bodies-b");
    const box = page.locator(".rt-bodies");

    await pick(1);
    await tap(bodyBtn);
    await box.locator(".call-archive button.text").first().waitFor();
    await tap(box.locator(".call-archive button.text").first());
    await box.locator(".call-archive .call-body").nth(1).waitFor();
    assert.equal(seen.calls.filter((id) => id === "100").length, 1);
    assert.equal(seen.archives.length, 1);

    // Leave Routing while archive preview is rendered: hidden view must immediately
    // drop cached preview and rendered DOM, and not retain the archive on return.
    await page.evaluate(() => show("agents"));
    await page.locator("#view-routing").waitFor({ state: "hidden" });
    await page.waitForTimeout(100);
    assert.equal(await box.evaluate((e) => e.childElementCount), 0, "leaving Routing must clear rendered .rt-bodies DOM");
    assert.equal(await box.evaluate((e) => e.hidden), true, "leaving Routing hides and empties .rt-bodies");

    await page.evaluate(() => show("routing"));
    await page.locator("#view-routing").waitFor({ state: "visible" });
    await box.locator(".call-archive button.text").first().waitFor();
    assert.equal(await box.locator(".call-archive .call-details").count(), 0, "leaving Routing must drop cached archive preview");
    assert.equal(seen.calls.filter((id) => id === "100").length, 2, "returning to an open disclosure re-reads only the active route");
    assert.equal(seen.archives.length, 1, "returning to Routing must not auto-fetch the archive until asked");
    assert.deepEqual(errors, []);
  });

  test(`${engine}: opening a route from another day closes the previous request preview`, async (t) => {
    const seen = { calls: [], archives: [] };
    const { page, errors, tap, pick } = await openPage(engine, t, seen);
    const bodyBtn = page.locator(".rt-log-head .rt-bodies-b");
    const box = page.locator(".rt-bodies");

    await pick(1);
    await tap(bodyBtn);
    await tap(box.locator(".call-archive button.text").first());
    await box.locator(".call-archive .call-body").nth(1).waitFor();
    assert.equal(seen.archives.length, 1);

    // Usage opens the route by ID and time. A historical trace can reuse
    // the same numeric ID, but it should start with a closed disclosure.
    await page.evaluate(async ({ id, time }) => {
      await window.openRoute(id, time);
      await new Promise((done) => requestAnimationFrame(() => done()));
    }, otherRoute);
    assert.equal(await bodyBtn.getAttribute("aria-expanded"), "false", "opening another day kept the previous request preview open");
    assert.equal(await box.evaluate((e) => e.childElementCount), 0);
    assert.deepEqual(seen.calls, ["100"]);
    assert.equal(seen.archives.length, 1);

    await tap(bodyBtn);
    await tap(box.locator(".call-archive button.text").first());
    await box.locator(".call-archive .call-body").nth(1).waitFor();
    assert.deepEqual(seen.calls, ["100", "100"]);
    assert.deepEqual(seen.archives, [day + "/abc100", otherRoute.archive]);
    assert.deepEqual(errors, []);
  });

  test(`${engine}: closing, switching requests and leaving Routing abort in-flight call and archive reads`, async (t) => {
    const seen = { calls: [], archives: [] };
    const { page, errors, tap, pick } = await openPage(engine, t, seen);
    const bodyBtn = page.locator(".rt-log-head .rt-bodies-b");
    const box = page.locator(".rt-bodies");

    await page.evaluate(() => {
      const send = window.fetch.bind(window);
      window.__holdKind = "";
      window.__held = [];
      window.fetch = (url, options = {}) => {
        const endpoint = new URL(url, document.baseURI);
        if ((window.__holdKind === "call" && endpoint.pathname === "/api/gateway/call") ||
            (window.__holdKind === "archive" && endpoint.pathname === "/api/archive")) {
          const rec = { url: endpoint.href, hasSignal: !!options.signal, aborted: false };
          window.__held.push(rec);
          return new Promise((resolve, reject) => {
            if (options.signal) {
              if (options.signal.aborted) { rec.aborted = true; reject(options.signal.reason || new DOMException("Aborted", "AbortError")); return; }
              options.signal.addEventListener("abort", () => {
                rec.aborted = true;
                reject(options.signal.reason || new DOMException("Aborted", "AbortError"));
              }, { once: true });
            }
          });
        }
        return send(url, options);
      };
    });

    // In-flight /api/gateway/call aborted on close
    await pick(0);
    await page.evaluate(() => { window.__holdKind = "call"; window.__held = []; });
    await tap(bodyBtn);
    await page.waitForFunction(() => window.__held.length === 1);
    assert.deepEqual(await page.evaluate(() => ({ hasSignal: window.__held[0].hasSignal, aborted: window.__held[0].aborted })), { hasSignal: true, aborted: false });
    await tap(bodyBtn);
    await box.waitFor({ state: "hidden" });
    assert.equal(await page.evaluate(() => window.__held[0].aborted), true, "closing disclosure must abort in-flight call-body fetch");

    // In-flight /api/gateway/call aborted on switching requests
    await page.evaluate(() => { window.__held = []; });
    await tap(bodyBtn);
    await page.waitForFunction(() => window.__held.length === 1);
    await pick(2);
    await box.waitFor({ state: "hidden" });
    assert.equal(await page.evaluate(() => window.__held[0].aborted), true, "switching requests must abort in-flight call-body fetch");

    // In-flight /api/gateway/call aborted on leaving Routing
    await pick(0);
    await page.evaluate(() => { window.__held = []; });
    await tap(bodyBtn);
    await page.waitForFunction(() => window.__held.length === 1);
    await page.evaluate(() => show("agents"));
    await page.locator("#view-routing").waitFor({ state: "hidden" });
    await page.waitForFunction(() => window.__held[0]?.aborted === true);

    // Return to Routing, close, and test in-flight /api/archive abort on close and page leave
    await page.evaluate(() => { window.__holdKind = ""; show("routing"); });
    await page.locator("#view-routing").waitFor({ state: "visible" });
    await pick(1);
    await tap(bodyBtn);
    await box.locator(".call-archive button.text").first().waitFor();
    await page.evaluate(() => { window.__holdKind = "archive"; window.__held = []; });
    await tap(box.locator(".call-archive button.text").first());
    await page.waitForFunction(() => window.__held.length === 1);
    assert.deepEqual(await page.evaluate(() => ({ hasSignal: window.__held[0].hasSignal, aborted: window.__held[0].aborted })), { hasSignal: true, aborted: false });
    await tap(bodyBtn);
    await box.waitFor({ state: "hidden" });
    assert.equal(await page.evaluate(() => window.__held[0].aborted), true, "closing disclosure must abort in-flight archive fetch");

    await tap(bodyBtn);
    await box.locator(".call-archive button.text").first().waitFor();
    await page.evaluate(() => { window.__held = []; });
    await tap(box.locator(".call-archive button.text").first());
    await page.waitForFunction(() => window.__held.length === 1);
    await page.evaluate(() => show("agents"));
    await page.locator("#view-routing").waitFor({ state: "hidden" });
    await page.waitForFunction(() => window.__held[0]?.aborted === true);
    assert.deepEqual(errors, []);
  });
}
