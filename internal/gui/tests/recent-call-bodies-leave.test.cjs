// Run with Node's test runner and Playwright on the module path; see README.md.
// Leaving Gateway through show() cancels in-flight recent-call body reads,
// clears callBodies, expandedCalls, wireOpen, pagination expansion and #activity
// DOM, discards any stale pre-leave reply, and restores collapsed rows on
// return without reloading, duplicating or triggering unsolicited body fetches.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");
const { openPage } = require("./reader.cjs");

const assets = process.env.MAGPIE_GUI_ASSETS
  ? path.resolve(process.env.MAGPIE_GUI_ASSETS)
  : (process.env.MAGPIE_RECENT_ASSETS ? path.resolve(process.env.MAGPIE_RECENT_ASSETS) : path.resolve(__dirname, "../assets"));

const at = new Date(Date.now() - 1000).toISOString();
const calls = Array.from({ length: 25 }, (_, i) => ({
  id: 30 - i,
  time: i ? at : new Date().toISOString(),
  agent: "codex",
  model: "fixture/m",
  from: "chat",
  to: "chat",
  status: 200,
  error: "",
  ms: 900,
}));
const headers = {
  request: { "User-Agent": ["codex"] },
  upstream: [{
    method: "POST",
    url: "https://api.example.invalid/v1/chat/completions",
    proto: "HTTP/1.1",
    status: 200,
    ms: 300,
    request: { "Content-Type": ["application/json"] },
    response: { "Content-Type": ["application/json"] },
  }],
};

function deferred() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(`${engine}: leaving Gateway aborts in-flight reads, clears Recent calls state and DOM, and restores cleanly on return`, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    const gates = new Map();
    t.after(async () => {
      for (const list of gates.values()) for (const g of list) g.release.resolve();
      await browser.close();
    });
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    page.setDefaultTimeout(5000);
    page.setDefaultNavigationTimeout(60000);
    const errors = [];
    page.on("pageerror", (e) => errors.push(e.message));

    const seen = [];
    const queueGate = (id, body) => {
      const gate = { started: deferred(), release: deferred(), body };
      const list = gates.get(id) || [];
      list.push(gate);
      gates.set(id, list);
      return gate;
    };

    await page.route("**/*", async (route) => {
      const url = new URL(route.request().url());
      const json = (data, status = 200) => route.fulfill({ json: data, status }).catch(() => {});
      if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: 'window.bootPrefs = {lang:"en",theme:"light",web:true};' });
      if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
      if (url.pathname === "/api/state") return json({ agents: [], profiles: [], settings: { lang: "en", theme: "light" } });
      if (url.pathname === "/api/providers") {
        return json({
          presets: [],
          excluded: [],
          providers: [{ id: "fixture", name: "Fixture", icon: "generic", key: { set: true, masked: "fixture" }, models: [{ id: "m", name: "M", on: true }], agents: [] }],
          gateway: { running: true, window: true, mine: true, url: "http://127.0.0.1:3999", calls, groups: [] },
        });
      }
      if (url.pathname === "/api/gateway/call") {
        const id = Number(url.searchParams.get("id"));
        seen.push(id);
        const list = gates.get(id);
        const gate = list?.length ? list.shift() : null;
        if (gate) {
          gate.started.resolve();
          await gate.release.promise;
          return json(gate.body);
        }
        return json({ requestBody: `{"call":${id}}`, responseBody: `{"ok":${id}}`, headers });
      }
      if (url.pathname === "/api/groups") return json({ groups: [] });
      if (url.pathname === "/api/plugins") return json({ plugins: [] });
      if (url.pathname === "/api/gateway/trace") return json({ mine: true, now: calls[0].time, seq: 1, totals: {}, routes: [] });
      if (url.pathname.startsWith("/api/")) return json({});
      const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
      return route.fulfill({
        body: await fs.readFile(file),
        contentType: { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml" }[path.extname(file)],
      });
    });

    await page.goto("http://magpie.test/?view=providers");
    await page.locator("#providers .provider").first().waitFor();
    await page.evaluate(() => {
      const realFetch = window.fetch.bind(window);
      window.__callSignals = [];
      window.__staleHold = null;
      window.fetch = (url, options = {}) => {
        const s = String(url);
        if (s.startsWith("/api/gateway/call?")) {
          const rec = { url: s, hasSignal: !!options.signal, aborted: false };
          if (options.signal) {
            if (options.signal.aborted) rec.aborted = true;
            else options.signal.addEventListener("abort", () => { rec.aborted = true; }, { once: true });
          }
          window.__callSignals.push(rec);
          if (window.__staleHold && s === window.__staleHold.url) {
            const hold = window.__staleHold;
            window.__staleHold = null;
            return new Promise((resolve) => {
              hold.resolve = (payload) => resolve(new Response(JSON.stringify(payload), {
                status: 200,
                headers: { "Content-Type": "application/json" },
              }));
              hold.started();
            });
          }
        }
        return realFetch(url, options);
      };
      const realApi = window.api;
      window.__callFetches = [];
      window.api = function (p, ...rest) {
        const out = realApi.call(this, p, ...rest);
        if (typeof p === "string" && p.startsWith("gateway/call?")) {
          window.__callFetches.push(out.then(() => {}, () => {}));
        }
        return out;
      };
    });

    const flushFetch = async (index) => {
      await page.evaluate(async (i) => {
        await window.__callFetches[i];
        for (let step = 0; step < 8; step++) await Promise.resolve();
      }, index);
    };

    const snapshot = () => page.evaluate(() => ({
      bodies: callBodies.size,
      expanded: expandedCalls.size,
      wire: wireOpen.size,
      callsShown,
      callsPage,
      activityChildren: document.querySelector("#activity").childElementCount,
      callItems: document.querySelectorAll("#activity .call-item").length,
      hasMore: !!document.querySelector("#activity .activity-more"),
      gatewayHidden: document.querySelector("#view-gateway").hidden,
      sameDocument: window.__sameDocument === 1,
      sameGatewayCard: document.querySelector("#gateway").__sameCard === 1,
    }));

    // 1. Inside Gateway: pending dedup, in-memory reopen, HTTP headers and pagination work as before
    await openPage(page, "gateway");
    const rows = page.locator("#activity .call-item");
    await rows.first().waitFor();
    assert.equal(await rows.count(), 20);
    assert.deepEqual(seen, []);

    const gate30 = queueGate(30, { requestBody: '{"msg":"hello-30"}', responseBody: '{"reply":"world-30"}', headers });
    await rows.nth(0).locator(".call").click();
    await gate30.started.promise;
    await rows.nth(0).getByText("Fetching…", { exact: true }).waitFor();
    await rows.nth(0).locator(".call").press("Enter");
    await rows.nth(0).locator(".call").press("Space");
    assert.deepEqual(seen, [30], "reopening a pending call inside Gateway does not duplicate it");
    gate30.release.resolve();
    await rows.nth(0).locator(".call-body pre").first().waitFor();
    await rows.nth(0).locator(".call-wire-toggle").click();
    await rows.nth(0).locator(".call-wire-grid").waitFor();
    await rows.nth(0).locator(".call").click();
    await rows.nth(0).locator(".call").click();
    assert.deepEqual(seen, [30], "reopening a loaded call inside Gateway reuses callBodies");
    await page.locator("#activity .activity-more").evaluate((b) => b.click());
    assert.equal(await rows.count(), 25, "Show more expands the recent calls page");

    // 2. Start a second pending fetch, mark DOM identity, then leave Gateway through show()
    const gate29 = queueGate(29, { requestBody: '{"msg":"late-29"}', responseBody: '{"reply":"late-29"}', headers });
    await rows.nth(1).locator(".call").click();
    await gate29.started.promise;
    await rows.nth(1).getByText("Fetching…", { exact: true }).waitFor();
    assert.deepEqual(seen, [30, 29]);
    assert.deepEqual(
      await page.evaluate(() => window.__callSignals[window.__callSignals.length - 1]),
      { url: "/api/gateway/call?id=29", hasSignal: true, aborted: false },
      "in-flight recent-call fetch carries an AbortSignal"
    );

    await page.evaluate(() => {
      window.__sameDocument = 1;
      document.querySelector("#gateway").__sameCard = 1;
    });

    await openPage(page, "providers");
    assert.equal(
      await page.evaluate(() => window.__callSignals[window.__callSignals.length - 1].aborted),
      true,
      "leaving Gateway aborts in-flight recent-call body fetch"
    );
    gate29.release.resolve();
    await flushFetch(1);
    assert.deepEqual(await snapshot(), {
      bodies: 0,
      expanded: 0,
      wire: 0,
      callsShown: 20,
      callsPage: 20,
      activityChildren: 0,
      callItems: 0,
      hasMore: false,
      gatewayHidden: true,
      sameDocument: true,
      sameGatewayCard: true,
    }, "leaving Gateway releases callBodies, disclosure sets, pagination and #activity DOM");

    // 3. Return to Gateway with unchanged /api/providers: restores collapsed first page cleanly
    const providersRefresh = page.waitForResponse((r) => new URL(r.url()).pathname === "/api/providers");
    await openPage(page, "gateway");
    await providersRefresh;
    await rows.first().waitFor();
    await page.evaluate(async () => {
      for (let step = 0; step < 6; step++) await Promise.resolve();
    });
    assert.deepEqual(await snapshot(), {
      bodies: 0,
      expanded: 0,
      wire: 0,
      callsShown: 20,
      callsPage: 20,
      activityChildren: 21,
      callItems: 20,
      hasMore: true,
      gatewayHidden: false,
      sameDocument: true,
      sameGatewayCard: true,
    }, "returning to Gateway restores collapsed first page with unchanged calls and no duplicates");
    assert.deepEqual(seen, [30, 29], "returning to Gateway triggers no unsolicited body fetches");

    // Reopening call 30 after return fetches freshly with HTTP headers reset to folded
    const gate30Again = queueGate(30, { requestBody: '{"msg":"fresh-30"}', responseBody: '{"reply":"fresh-30"}', headers });
    await rows.nth(0).locator(".call").click();
    await gate30Again.started.promise;
    gate30Again.release.resolve();
    await rows.nth(0).locator(".call-body pre").first().waitFor();
    assert.deepEqual(seen, [30, 29, 30], "reopening after leaving re-reads call bodies");
    assert.equal(await rows.nth(0).locator(".call-wire-toggle").getAttribute("aria-expanded"), "false", "HTTP headers disclosure was reset on leave");
    assert.equal(await rows.nth(0).locator(".call-wire-grid").count(), 0);

    // 4. Cross-visit stale response defense: even a pre-leave promise settling late after return is discarded
    await page.evaluate(() => {
      window.__staleReady = new Promise((r) => {
        window.__staleHold = { url: "/api/gateway/call?id=28", started: r, resolve: null };
        window.__staleHandle = window.__staleHold;
      });
    });
    await rows.nth(2).locator(".call").click();
    await page.evaluate(() => window.__staleReady);
    await rows.nth(2).getByText("Fetching…", { exact: true }).waitFor();

    await openPage(page, "providers");
    assert.equal((await snapshot()).bodies, 0);
    assert.equal((await snapshot()).activityChildren, 0);
    assert.equal(await page.evaluate(() => window.__callSignals[window.__callSignals.length - 1].aborted), true);

    const returnRefresh = page.waitForResponse((r) => new URL(r.url()).pathname === "/api/providers");
    await openPage(page, "gateway");
    await returnRefresh;
    await rows.nth(2).waitFor();

    const gate28Fresh = queueGate(28, { requestBody: '{"msg":"FRESH-28"}', responseBody: '{"reply":"FRESH-28"}', headers });
    await rows.nth(2).locator(".call").click();
    await gate28Fresh.started.promise;
    assert.deepEqual(seen, [30, 29, 30, 28]);

    await page.evaluate((payload) => window.__staleHandle.resolve(payload), { requestBody: '{"msg":"STALE-28"}', responseBody: '{"reply":"STALE-28"}', headers });
    await flushFetch(3);
    assert.equal(await rows.nth(2).locator(".call-body").count(), 0, "stale pre-leave reply must not render over new pending fetch");
    await rows.nth(2).getByText("Fetching…", { exact: true }).waitFor();

    gate28Fresh.release.resolve();
    await flushFetch(4);
    await rows.nth(2).locator(".call-body pre").first().waitFor();
    const text28 = await rows.nth(2).innerText();
    assert(text28.includes("FRESH-28"));
    assert(!text28.includes("STALE-28"));
    await rows.nth(2).locator(".call").click();
    await rows.nth(2).locator(".call").click();
    assert.deepEqual(seen, [30, 29, 30, 28], "reopening after return still reuses the new in-memory copy");

    assert.deepEqual(errors, []);
  });
}
