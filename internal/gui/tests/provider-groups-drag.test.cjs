// Run with Node's test runner and Playwright on the module path; see README.md.
// chen on Discord: the Providers page's own groups (#7230) come in the
// order the user puts them in (a new one last), and the providers in no
// group under an Ungrouped header among them, last until it is moved, and
// a group dragged past it stays past it. A group's grip, in the margin before its
// name and drawn only with the pointer on the header, drags it among the
// groups (Alt+↑/↓ moves it too), and a wheel turned while it is held
// scrolls the page under it. A row's logo drags it into another group,
// out of one, or onto a folded group's header, from a group or from no
// group; where it is let go is its place in the one order. The order of
// the groups, Ungrouped's place and what is in each are saved by magpie,
// so a reload has them. In all five languages at 1100px and 420px on Chromium and WebKit;
// MAGPIE_ASSETS selects older assets to see it fail, BROWSER, LANGS and
// WIDTHS narrow a run, and ARTIFACT_DIR keeps a screenshot of each.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const ASSETS = path.resolve(process.env.MAGPIE_ASSETS || path.join(__dirname, "../assets"));
const prov = (id, name, extra = {}) => ({
  id, name, icon: "generic", host: id + ".example.com", chat: "https://" + id + ".example.com/v1", responses: "", anthropic: "", catalog: "",
  models: [{ id: id + "-chat", name: name + " Chat", on: true }], agents: [], fallback: [], headers: {},
  key: { set: true, masked: "sk-…" + id }, keyList: [], balanceToken: { takes: false, set: false }, proxy: "", ...extra,
});

function server(lang, partialSave = false, rowCommitted, groupsCommitted) {
  const extra = Array.from({ length: 12 }, (_, i) => prov("spare-" + i, "Spare " + i));
  const providers = {
    providers: [prov("openai", "OpenAI"), prov("relay-a", "Relay A"), prov("anthropic", "Anthropic"), prov("relay-b", "Relay B"),
      prov("deepseek", "DeepSeek"), prov("relay-c", "Relay C"), prov("relay-d", "Relay D"), ...extra, prov("old-off", "Old Off", { off: true })],
    presets: [], excluded: [], gateway: { running: true, window: true },
  };
  let groups = [
    { id: "g-relays", name: "Relays", members: ["relay-a", "relay-b", "relay-c"] },
    { id: "g-official", name: "Official", members: ["openai", "anthropic"] },
    { id: "g-folded", name: "Folded", members: ["relay-d"], folded: true },
  ];
  const sdkID = "sdk-options.fixture-vendor";
  if (partialSave) {
    providers.providers[3] = prov(sdkID, "SDK Vendor", { extensionOptions: {
      module: "options.fixture", provider: "vendor", packageRevision: "rev-a", configVersion: "0", options: [],
    } });
    groups[0].members[1] = sdkID;
  }
  const posted = [];
  // as provgroups.go: where the providers in none go, null for last
  let at = null;
  const putAt = (a, n) => (a == null || a < 0 || a >= n ? null : a);
  const list = () => ({ ...providers, providerGroups: groups, providerUngroupedAt: at });
  const route = async (route) => {
    const request = route.request(), url = new URL(request.url());
    const json = (data, status = 200) => route.fulfill({ status, json: data });
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: `window.bootPrefs = {lang:"${lang}",theme:"light",web:false};` });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json({ agents: [], profiles: [], settings: { lang, theme: "light" } });
    if (request.method() !== "GET" && url.pathname !== "/api/update/using" && url.pathname !== "/api/page-away") posted.push([url.pathname, request.postDataJSON()]);
    // PVG_DELAY=ms answers each save that late, as a loaded machine does
    if (request.method() !== "GET" && process.env.PVG_DELAY) await new Promise((r) => setTimeout(r, +process.env.PVG_DELAY));
    if (rowCommitted && ["/api/provider/off", "/api/provider/usefirst"].includes(url.pathname)) {
      const row = providers.providers.find((p) => p.id === request.postDataJSON().id);
      if (url.pathname === "/api/provider/off") row.off = true;
      else row.useFirst = request.postDataJSON().useFirst;
      const body = JSON.stringify(list());
      await rowCommitted();
      return route.fulfill({ contentType: "application/json", body });
    }
    if (url.pathname === "/api/providers/groups") {
      // as provgroups.go: the list's order is kept, a group's fold is the
      // fold route's, and Ungrouped's place is sent or stays after the
      // same groups
      const body = request.postDataJSON(), was = groups;
      groups = body.groups.map((g) => ({ ...g, folded: groups.find((x) => x.id === g.id)?.folded || false }));
      if ("ungroupedAt" in body) at = putAt(body.ungroupedAt, groups.length);
      else if (at != null) { const above = new Set(was.slice(0, at).map((g) => g.id)); at = putAt(groups.filter((g) => above.has(g.id)).length, groups.length); }
      if (partialSave) {
        // The fold route has already opened this group in another window.
        groups.find((g) => g.id === "g-folded").folded = false;
        providers.providers = providers.providers.filter((p) => p.id !== "spare-11");
      }
      const reply = { providerGroups: groups, providerUngroupedAt: at };
      if (groupsCommitted) await groupsCommitted();
      return json(reply);
    }
    if (url.pathname === "/api/providers/arrange") {
      const { order } = request.postDataJSON();
      if (order.includes("spare-11") && !providers.providers.some((p) => p.id === "spare-11")) {
        return route.fulfill({ status: 400, body: 'no provider "spare-11"' });
      }
      providers.providers = order.map((id) => providers.providers.find((p) => p.id === id));
      return json(list());
    }
    if (url.pathname === "/api/providers") return json(list());
    if (url.pathname === "/api/groups") return json({ groups: [] });
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(ASSETS, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    await route.fulfill({ body: await fs.readFile(file), contentType });
  };
  return { posted, route, groups: () => groups.map((g) => [g.name, g.members]), order: () => providers.providers.map((p) => p.id), at: () => at };
}

// the page from the top: each group's header, then what is in no group,
// under its Ungrouped header (at: how many groups are over it)
const layout = (page) => page.evaluate(() => {
  const vis = (e) => !!e && e.getClientRects().length > 0;
  const ids = (l) => [...(l?.children || [])].filter((r) => vis(r) && r.matches(".provider")).map((r) => r.dataset.id);
  const heads = [...document.querySelectorAll("#pvGroups > .pv-ghead")].filter(vis), u = document.querySelector("#pvGroups > .pv-gnone");
  const none = document.querySelector("#providers");
  return {
    groups: heads.filter((h) => h !== u).map((h) => [h.querySelector(".label").textContent, ids(h.nextElementSibling)]),
    none: ids(none),
    at: vis(u) ? heads.indexOf(u) : null,
    label: u?.querySelector(".label").textContent === t("Ungrouped"),
    // its list right under it
    gap: vis(u) && vis(none) && u.nextElementSibling === none ? Math.round(none.getBoundingClientRect().top - u.getBoundingClientRect().bottom) : null,
  };
});
const overflow = (page) => page.evaluate(() => {
  const out = [], v = document.querySelector("#view-providers"), r = v.getBoundingClientRect();
  if (document.documentElement.scrollWidth > document.documentElement.clientWidth) out.push("page");
  if (v.scrollWidth > v.clientWidth) out.push("view " + v.scrollWidth + ">" + v.clientWidth);
  for (const e of v.querySelectorAll(".pv-ghead > *")) {
    const b = e.getBoundingClientRect();
    if (b.width && (b.left < r.left - 0.5 || b.right > r.right + 0.5)) out.push(e.className + " " + b.left + "-" + b.right);
  }
  return out;
});

const LANGS = process.env.LANGS ? process.env.LANGS.split(",") : ["en", "zh", "zh-TW", "ja", "de"];
const WIDTHS = process.env.WIDTHS ? process.env.WIDTHS.split(",").map(Number) : [1100, 420];
for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(engine + ": SDK row keeps saved membership when provider order fails", { timeout: 60000 }, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    const s = server("en", true);
    let releaseMembership, membershipStarted;
    const membership = new Promise((resolve) => { membershipStarted = resolve; });
    const holdMembership = new Promise((resolve) => { releaseMembership = resolve; });
    let release;
    const gate = new Promise((resolve) => { release = resolve; });
    t.after(release);
    await page.route("**/*", async (route) => {
      const pathname = new URL(route.request().url()).pathname;
      if (pathname === "/api/providers/groups") {
        membershipStarted();
        await holdMembership;
      }
      if (pathname === "/api/providers" && s.posted.some(([url]) => url.endsWith("/arrange"))) await gate;
      await s.route(route);
    });
    await page.goto("http://magpie.test/?view=providers");
    const id = "sdk-options.fixture-vendor";
    const handle = page.locator(`.pv-glist[data-group="g-relays"] [data-id="${id}"] .pv-handle`);
    await handle.waitFor();
    const from = await handle.boundingBox(), to = await page.locator('.pv-glist [data-id="anthropic"]').boundingBox();
    const x = from.x + from.width / 2, y = from.y + from.height / 2;
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x, y + 6, { steps: 3 });
    await page.locator(".row.provider.dragging").waitFor();
    await page.mouse.move(x, to.y + 4, { steps: 12 });
    await page.mouse.up();
    try {
      await membership;
      // Complete a real inventory refresh while the server still has the old
      // membership and order. Its result must leave the optimistic drop intact.
      await page.evaluate(() => loadProviders());
      assert.deepEqual((await layout(page)).groups[1], ["Official", ["openai", id, "anthropic"]],
        "pre-commit inventory replaced the pending drop");
      releaseMembership();
      await page.waitForFunction(() => document.querySelector("#status").textContent.includes("spare-11"));
      assert.deepEqual(s.posted.filter(([url]) => url.startsWith("/api/providers/")).map(([url]) => url),
        ["/api/providers/groups", "/api/providers/arrange"]);
      const current = await layout(page);
      assert.deepEqual(current.groups[1], ["Official", ["openai", "anthropic", id]], "keep membership with the prior order");
      assert.deepEqual(current.groups[2], ["Folded", ["relay-d"]], "keep the server's canonical fold");
      assert.match(await page.locator("#status").innerText(), /Saved.*Provider order.*spare-11/);
    } finally { releaseMembership(); release(); }
    await page.locator('#providers [data-id="spare-11"]').waitFor({ state: "detached" });
    const refreshed = await layout(page);
    await page.reload();
    await page.locator(`.pv-glist[data-group="g-official"] [data-id="${id}"]`).waitFor();
    const reloaded = await layout(page);
    assert.deepEqual(refreshed.groups, reloaded.groups);
    assert.deepEqual(refreshed.none, reloaded.none);
  });
  test(engine + ": a newer group save survives an older failed SDK row arrange", { timeout: 60000 }, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    const s = server("en", true);
    let arrangeStarted, release;
    const started = new Promise((resolve) => { arrangeStarted = resolve; });
    const gate = new Promise((resolve) => { release = resolve; });
    await page.route("**/*", async (route) => {
      if (new URL(route.request().url()).pathname === "/api/providers/arrange") {
        arrangeStarted();
        await gate;
      }
      await s.route(route);
    });
    await page.goto("http://magpie.test/?view=providers");
    const id = "sdk-options.fixture-vendor";
    const handle = page.locator(`.pv-glist[data-group="g-relays"] [data-id="${id}"] .pv-handle`);
    await handle.waitFor();
    const from = await handle.boundingBox(), to = await page.locator('.pv-glist [data-id="anthropic"]').boundingBox();
    const x = from.x + from.width / 2, y = from.y + from.height / 2;
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x, y + 6, { steps: 3 });
    await page.locator(".row.provider.dragging").waitFor();
    await page.mouse.move(x, to.y + 4, { steps: 12 });
    await page.mouse.up();
    try {
      await started;
      const saved = page.waitForResponse((r) => r.url().endsWith("/api/providers/groups"));
      await page.locator('.pv-ghead[data-group="g-official"] .pv-ggrip').press("Alt+ArrowUp");
      await (await saved).finished();
      assert.deepEqual((await layout(page)).groups[0], ["Official", ["openai", id, "anthropic"]]);
    } finally { release(); }
    // No manual reload: the last outstanding mutation must reconcile the order.
    await page.waitForFunction(() => !document.querySelector('#providers [data-id="spare-11"]'), null, { timeout: 5000 });
    assert.deepEqual((await layout(page)).groups[0], ["Official", ["openai", "anthropic", id]]);
    assert.doesNotMatch(await page.locator("#status").innerText(), /spare-11/);
  });
  for (const action of ["rename", "arrange"]) test(engine + ": a row drop waiting for membership while a newer " + action + " saves", { timeout: 60000 }, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    let membershipCommitted, release;
    const committed = new Promise((resolve) => { membershipCommitted = resolve; });
    const gate = new Promise((resolve) => { release = resolve; });
    let first = true;
    const s = server("en", false, undefined, () => {
      if (!first) return;
      first = false;
      membershipCommitted();
      return gate;
    });
    await page.route("**/*", s.route);
    await page.goto("http://magpie.test/?view=providers");
    const handle = page.locator('.pv-glist [data-id="relay-b"] .pv-handle');
    await handle.waitFor();
    const from = await handle.boundingBox(), to = await page.locator('.pv-glist [data-id="anthropic"]').boundingBox();
    const x = from.x + from.width / 2, y = from.y + from.height / 2;
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x, y + 6, { steps: 3 });
    await page.locator(".row.provider.dragging").waitFor();
    await page.mouse.move(x, to.y + 4, { steps: 12 });
    await page.mouse.up();
    const renamed = action === "rename";
    try {
      await committed;
      const endpoint = renamed ? "/groups" : "/arrange";
      const saved = page.waitForResponse((r) => r.url().endsWith("/api/providers" + endpoint) && r.ok());
      if (renamed) {
        const head = page.locator('.pv-ghead[data-group="g-official"]');
        await head.hover();
        await head.locator(".pv-gmore").click();
        await page.locator(".row-menu .rm-item", { hasText: "Rename" }).click();
        const input = page.locator(".pv-ghead .rename-in");
        await input.fill("Renamed");
        await input.press("Enter");
      } else {
        await handle.press("Alt+ArrowUp");
      }
      await (await saved).finished();
      await page.waitForFunction(() => providerListWrites === 1);
    } finally { release(); }
    await page.waitForFunction(() => providerListWrites === 0 && providerListReconciling === 0);
    const orders = s.posted.filter(([url]) => url === "/api/providers/arrange").map(([, body]) => body.order);
    const expected = renamed ? ["openai", "relay-a", "relay-b", "anthropic"] : ["relay-b", "openai", "relay-a", "anthropic"];
    assert.deepEqual(orders.map((order) => order.slice(0, 4)), [expected], "exactly the still-current order should be sent");
    assert.deepEqual(s.order().slice(0, 4), expected);
    assert.deepEqual(s.groups()[1], [renamed ? "Renamed" : "Official", ["openai", "anthropic", "relay-b"]]);
    assert.deepEqual((await layout(page)).groups[1], renamed
      ? ["Renamed", ["openai", "relay-b", "anthropic"]]
      : ["Official", ["relay-b", "openai", "anthropic"]]);
  });
  for (const action of ["switch", "Use first"]) test(engine + ": an older " + action + " response preserves a newer row drop", { timeout: 60000 }, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    let committed, release;
    const saved = new Promise((resolve) => { committed = resolve; });
    const gate = new Promise((resolve) => { release = resolve; });
    const s = server("en", false, () => { committed(); return gate; });
    let holdState = false, stateStarted, releaseState;
    const stateRead = new Promise((resolve) => { stateStarted = resolve; });
    const stateGate = new Promise((resolve) => { releaseState = resolve; });
    await page.route("**/*", async (route) => {
      if (holdState && new URL(route.request().url()).pathname === "/api/state") {
        stateStarted();
        await stateGate;
      }
      await s.route(route);
    });
    await page.goto("http://magpie.test/?view=providers");
    const handle = page.locator('.pv-glist [data-id="relay-b"] .pv-handle');
    await handle.waitFor();
    if (action === "switch") {
      await page.evaluate(() => {
        const original = switchProvider;
        switchProvider = (...args) => (window.rowActionDone = original(...args));
      });
      await page.locator('.row[data-id="deepseek"] .pswitch').click();
    } else {
      await page.evaluate(() => {
        const original = openRowMenu;
        openRowMenu = (anchor, items, at) => {
          const flag = items.find((item) => item.name === "Use first");
          if (flag) {
            const run = flag.run;
            flag.run = () => (window.rowActionDone = run());
          }
          return original(anchor, items, at);
        };
      });
      await page.locator('.row[data-id="deepseek"] .name').click({ button: "right" });
      await page.locator(".row-menu .rm-item", { hasText: "Use first" }).click();
    }
    try {
      await saved;
      const from = await handle.boundingBox(), to = await page.locator('.pv-glist [data-id="anthropic"]').boundingBox();
      const x = from.x + from.width / 2, y = from.y + from.height / 2;
      await page.mouse.move(x, y);
      await page.mouse.down();
      await page.mouse.move(x, y + 6, { steps: 3 });
      await page.locator(".row.provider.dragging").waitFor();
      await page.mouse.move(x, to.y + 4, { steps: 12 });
      await page.mouse.up();
      await page.waitForFunction(() => document.querySelector("#status").textContent.includes("Moved to Official"));
      assert.deepEqual(s.order().slice(0, 4), ["openai", "relay-a", "relay-b", "anthropic"]);
      holdState = true;
    } finally { release(); }
    try {
      await stateRead;
      assert.deepEqual((await layout(page)).groups[1], ["Official", ["openai", "relay-b", "anthropic"]],
        "the old " + action + " snapshot repainted the list before reconciliation");
    } finally { releaseState(); }
    await page.evaluate(() => window.rowActionDone);
    assert.deepEqual((await layout(page)).groups[1], ["Official", ["openai", "relay-b", "anthropic"]]);
    assert.match(await page.locator("#status").innerText(), /Moved to Official/);
    if (action === "switch") assert.equal(await page.locator('#offProviders [data-id="deepseek"]').count(), 1);
    else assert.equal(await page.evaluate(() => provById("deepseek").useFirst), true);
  });
  test(engine + ": a newer Use first snapshot preserves a pending row drop", { timeout: 60000 }, async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    const page = await browser.newPage({ viewport: { width: 1100, height: 900 }, reducedMotion: "reduce" });
    const s = server("en", false, () => {});
    let started, release, reads = 0;
    const membership = new Promise((resolve) => { started = resolve; });
    const gate = new Promise((resolve) => { release = resolve; });
    await page.route("**/*", async (route) => {
      const path = new URL(route.request().url()).pathname;
      if (path === "/api/providers/groups") { started(); await gate; }
      if (path === "/api/providers" && s.posted.some(([url]) => url.endsWith("/arrange")) && ++reads === 1) {
        return route.fulfill({ status: 503, json: { error: "inventory temporarily unavailable" } });
      }
      await s.route(route);
    });
    await page.goto("http://magpie.test/?view=providers");
    const handle = page.locator('.pv-glist [data-id="relay-b"] .pv-handle');
    await handle.waitFor();
    const from = await handle.boundingBox(), to = await page.locator('.pv-glist [data-id="anthropic"]').boundingBox();
    const x = from.x + from.width / 2, y = from.y + from.height / 2;
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x, y + 6, { steps: 3 });
    await page.locator(".row.provider.dragging").waitFor();
    await page.mouse.move(x, to.y + 4, { steps: 12 });
    await page.mouse.up();
    try {
      await membership;
      await page.locator('.row[data-id="deepseek"] .name').click({ button: "right" });
      await page.locator(".row-menu .rm-item", { hasText: "Use first" }).click();
      await page.waitForFunction(() => document.querySelector("#status").textContent.includes("DeepSeek is used first"));
      assert.deepEqual((await layout(page)).groups[1], ["Official", ["openai", "relay-b", "anthropic"]],
        "the newer flag snapshot erased the still-pending membership");
    } finally { release(); }
    await page.waitForFunction(() => providerListReconciling === 0 && providerListWrites === 0 && provById("deepseek").useFirst);
    assert.equal(reads, 2, "retry the failed reconciliation on the idle list");
    assert.deepEqual(s.posted.filter(([url]) => url.startsWith("/api/provider")).map(([url]) => url),
      ["/api/provider/usefirst", "/api/providers/groups", "/api/providers/arrange"]);
    assert.deepEqual((await layout(page)).groups[1], ["Official", ["openai", "relay-b", "anthropic"]]);
  });
  test(engine + ": the Providers page's groups are dragged, and rows into them", { timeout: 600000 }, async (t) => {
    assert(["chromium", "webkit"].includes(engine), "BROWSER must be chromium or webkit");
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    for (const lang of LANGS) for (const width of WIDTHS) {
      await t.test(lang + " " + width + "px", async () => {
        const errors = [], s = server(lang);
        const open = async (motion = "reduce") => {
          const ctx = await browser.newContext({ viewport: { width, height: 640 }, reducedMotion: motion });
          const page = await ctx.newPage();
          page.setDefaultTimeout(5000);
          page.setDefaultNavigationTimeout(60000);
          page.on("pageerror", (e) => errors.push(e.message));
          page.on("dialog", (d) => { errors.push("native dialog: " + d.message()); d.dismiss(); });
          await page.route("**/*", s.route);
          await page.goto("http://magpie.test/?view=providers");
          await page.locator("#pvGroups > .pv-ghead").nth(2).waitFor();
          await page.evaluate(() => document.fonts.ready);
          return page;
        };
        let page = await open();
        const tr = (k, vars) => page.evaluate(([k, vars]) => t(k, vars), [k, vars]);
        const said = async (k, vars) => {
          await page.waitForFunction((s) => document.querySelector("#status")?.textContent.includes(s), await tr(k, vars));
          await page.evaluate(() => (document.querySelector("#status").textContent = ""));
        };
        // what the fake server holds once the page's save reaches it
        const settled = async (get, want, msg) => {
          for (const end = Date.now() + 5000; Date.now() < end; await new Promise((r) => setTimeout(r, 20))) {
            try { return assert.deepEqual(get(), want); } catch {}
          }
          assert.deepEqual(get(), want, msg);
        };
        // to the page's top as a reader goes there: a scroll made by script
        // is put back (backToReader)
        const top = async () => {
          const v = await page.locator("#view-providers").boundingBox();
          await page.mouse.move(v.x + v.width / 2, v.y + v.height - 20);
          await page.mouse.wheel(0, -100000);
          await page.waitForFunction(() => document.querySelector("#view-providers").scrollTop === 0);
        };
        const box = async (sel) => { const b = await page.locator(sel).boundingBox(); return { x: b.x + b.width / 2, y: b.y + b.height / 2, top: b.y, bottom: b.y + b.height }; };
        const NONE = ["deepseek", ...Array.from({ length: 12 }, (_, i) => "spare-" + i)];

        // the groups in the order they were made; the ones in no group
        // under Ungrouped, last
        let l = await layout(page);
        assert.deepEqual(l.groups, [["Relays", ["relay-a", "relay-b", "relay-c"]], ["Official", ["openai", "anthropic"]], ["Folded", []]]);
        assert.deepEqual(l.none, NONE);
        assert.equal(l.at, 3, "Ungrouped isn't last");
        assert(l.label, "Ungrouped isn't named");
        assert(l.gap >= 0 && l.gap <= 12, "no group's providers " + l.gap + "px under their header");
        assert.deepEqual(await overflow(page), []);

        // a group's grip: drawn only with the pointer on its header
        const head = (id) => `.pv-ghead[data-group="g-${id}"]`, grip = (id) => head(id) + " .pv-ggrip";
        const opacity = (id, o) => page.waitForFunction(([sel, o]) => getComputedStyle(document.querySelector(sel)).opacity === o, [grip(id), o], { timeout: 2000 });
        await page.mouse.move(width - 5, 635);
        await opacity("official", "0").catch(() => assert.fail("the grip shows with no pointer on the header"));
        await page.locator(head("official") + " .fold").hover();
        await opacity("official", "1").catch(() => assert.fail("the grip is hidden with the pointer on the header"));
        assert.equal(await page.locator(grip("official")).getAttribute("aria-label"), await tr("Arrange {agent}", { agent: "Official" }));

        // dragged over the first group: it goes first, and magpie keeps it
        let from = await box(grip("official")), to = await box(head("relays"));
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y - 6, { steps: 3 });
        await page.locator(".pv-ghead.dragging").waitFor();
        assert.equal(await page.locator(".pv-ghead.dragging + .pv-glist").isHidden(), true, "a held group's rows show");
        await page.mouse.move(from.x, to.top + 2, { steps: 8 });
        await page.mouse.up();
        await page.waitForFunction(() => document.querySelector("#pvGroups > .pv-ghead .label").textContent === "Official");
        await settled(() => s.groups(), [["Official", ["openai", "anthropic"]], ["Relays", ["relay-a", "relay-b", "relay-c"]], ["Folded", ["relay-d"]]]);
        assert.equal(await page.locator(".pv-ghead.dragging, .pv-slot").count(), 0);
        // Alt+↓ on the grip moves it a place down
        await page.locator(grip("official")).focus();
        await page.keyboard.press("Alt+ArrowDown");
        await page.waitForFunction(() => document.querySelector("#pvGroups > .pv-ghead .label").textContent === "Relays");
        await settled(() => s.groups().map((g) => g[0]), ["Relays", "Official", "Folded"]);

        // a row in one group dragged into another: between its rows, and
        // the same place in the one order
        await top();
        from = await box('.pv-glist > .row[data-id="relay-b"] .pv-handle');
        to = await box('.pv-glist > .row[data-id="anthropic"]');
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y + 6, { steps: 3 });
        await page.locator(".row.provider.dragging").waitFor();
        await page.mouse.move(from.x, to.top + 4, { steps: 12 });
        if (process.env.ARTIFACT_DIR) {
          await fs.mkdir(process.env.ARTIFACT_DIR, { recursive: true });
          await page.screenshot({ path: path.join(process.env.ARTIFACT_DIR, `${engine}-provider-groups-held-${lang}-${width}.png`) });
        }
        await page.mouse.up();
        await said("Moved to {group}", { group: "Official" });
        await page.waitForFunction(() => [...document.querySelectorAll('.pv-glist[data-group="g-official"] > .row')].map((r) => r.dataset.id).join() === "openai,relay-b,anthropic");
        await settled(() => s.groups(), [["Relays", ["relay-a", "relay-c"]], ["Official", ["openai", "anthropic", "relay-b"]], ["Folded", ["relay-d"]]]);
        await settled(() => s.order().slice(0, 4), ["openai", "relay-a", "relay-b", "anthropic"], "relay-b isn't before anthropic in the order");

        // one in no group dragged onto a folded group's header goes into it
        await top();
        from = await box('#providers > .row[data-id="deepseek"] .pv-handle');
        to = await box(head("folded"));
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y - 6, { steps: 3 });
        await page.locator(".row.provider.dragging").waitFor();
        await page.mouse.move(from.x, to.y, { steps: 12 });
        assert.equal(await page.locator(".pv-ghead.pv-drop .label").textContent(), "Folded", "the folded header isn't marked");
        await page.mouse.up();
        await said("Moved to {group}", { group: "Folded" });
        await settled(() => s.groups()[2], ["Folded", ["relay-d", "deepseek"]]);
        assert.equal(await page.locator('#providers > .row[data-id="deepseek"]').count(), 0);
        assert.equal(await page.locator('.pv-glist[data-group="g-folded"]').isHidden(), true, "the folded group opened");

        // a wheel turned while a row is held scrolls the page under it, and
        // the row goes where it is let go: out of its group, last of none
        await top();
        const view = page.locator("#view-providers");
        from = await box('.pv-glist > .row[data-id="relay-a"] .pv-handle');
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y + 6, { steps: 3 });
        await page.locator(".row.provider.dragging").waitFor();
        await page.mouse.move(from.x, 320, { steps: 8 });
        await page.mouse.wheel(0, 4000);
        await page.waitForFunction(() => { const v = document.querySelector("#view-providers"); return v.scrollTop + v.clientHeight >= v.scrollHeight - 80; });
        await page.waitForTimeout(100);
        const held = await page.locator(".row.provider.dragging").boundingBox();
        assert(held.y <= 320 && held.y + held.height >= 320, "the held row left the pointer: " + JSON.stringify(held));
        const under = await page.evaluate(() => { const s = document.querySelector(".pv-slot"); return s?.parentElement.id; });
        assert.equal(under, "providers", "the slot isn't in no group's list after the wheel");
        await page.mouse.up();
        await said("Provider order saved");
        await page.waitForFunction(() => !document.querySelector('.pv-glist > .row[data-id="relay-a"]'));
        await settled(() => s.groups()[0], ["Relays", ["relay-c"]]);
        assert(await view.evaluate((v) => v.scrollTop > 0), "letting go moved the page");

        // a wheel turned while a group is held: it goes last, past
        // Ungrouped, which stays after the two over it
        await top();
        from = await box(grip("relays"));
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y + 6, { steps: 3 });
        await page.locator(".pv-ghead.dragging").waitFor();
        await page.mouse.move(from.x, 320, { steps: 8 });
        await page.mouse.wheel(0, 4000);
        await page.waitForFunction(() => document.querySelector("#view-providers").scrollTop > 0);
        await page.waitForTimeout(100);
        const g = await page.locator(".pv-ghead.dragging").boundingBox();
        assert(g.y <= 320 && g.y + g.height >= 320, "the held group left the pointer: " + JSON.stringify(g));
        await page.mouse.up();
        await page.waitForFunction(() => [...document.querySelectorAll("#pvGroups > .pv-ghead:not(.pv-gnone) .label")].map((x) => x.textContent).join() === "Official,Folded,Relays");
        await settled(() => s.groups().map((g) => g[0]), ["Official", "Folded", "Relays"]);
        await settled(() => s.at(), 2, "Ungrouped isn't after the two over it");
        assert.equal((await layout(page)).at, 2);

        // a new group goes last, Ungrouped where it was
        await top();
        await page.locator('#providers > .row.provider[data-id="spare-0"] .name').click({ button: "right" });
        const menu = page.locator(".pop.row-menu");
        await menu.waitFor();
        await menu.locator(".rm-item", { hasText: await tr("Move to group") }).click();
        await menu.waitFor();
        await menu.locator(".rm-item", { hasText: await tr("Add a group…") }).click();
        const name = page.locator(".pv-ghead .rename-in");
        await name.waitFor();
        await name.fill("New");
        await name.press("Enter");
        await said("Moved to {group}", { group: "New" });
        await settled(() => s.groups().map((g) => g[0]), ["Official", "Folded", "Relays", "New"]);
        assert.equal(s.at(), 2);

        // a reload has it all as it was left
        await page.context().close();
        page = await open();
        l = await layout(page);
        assert.deepEqual(l.groups, [["Official", ["openai", "relay-b", "anthropic"]], ["Folded", []], ["Relays", ["relay-c"]], ["New", ["spare-0"]]]);
        assert.deepEqual(l.none.filter((x) => x !== "relay-a"), NONE.slice(2));
        assert(l.none.includes("relay-a"), "relay-a isn't in no group after a reload");
        assert.equal(l.at, 2, "Ungrouped's place wasn't kept");
        assert(l.gap >= 0 && l.gap <= 12, "no group's providers " + l.gap + "px under their header after a reload");
        assert.deepEqual(await overflow(page), []);
        if (process.env.ARTIFACT_DIR) {
          await fs.mkdir(process.env.ARTIFACT_DIR, { recursive: true });
          await page.locator(head("relays") + " .fold").hover();
          await page.screenshot({ path: path.join(process.env.ARTIFACT_DIR, `${engine}-provider-groups-drag-${lang}-${width}.png`) });
        }
        // with motion, what makes room slides there, and lands the same
        await page.context().close();
        page = await open("no-preference");
        // Relays and New are under Ungrouped's rows, below the fold: the
        // wheel brings them up (a scroll no reader made is put back).
        // WebKit glides a wheel's scroll over 10 to 14 frames (Chromium
        // lands it in one), so each is waited out, the view still for 5
        // frames, before a row is measured: a box read mid-glide is 20 to
        // 50px off, and the press missed spare-0's logo (#9405).
        const still = () => page.evaluate(() => new Promise((ok, no) => {
          const v = document.querySelector("#view-providers"), end = performance.now() + 4000;
          let was = v.scrollTop, n = 0;
          const look = () => {
            if (v.scrollTop !== was) { was = v.scrollTop; n = 0; } else if (++n >= 5) return ok();
            if (performance.now() > end) return no(new Error("the view kept scrolling: " + v.scrollTop));
            requestAnimationFrame(look);
          };
          requestAnimationFrame(look);
        }));
        for (let b; (b = await page.locator('.pv-glist > .row[data-id="spare-0"]').boundingBox()).y + b.height > page.viewportSize().height - 20;) {
          const was = await page.evaluate(() => document.querySelector("#view-providers").scrollTop);
          await page.mouse.move(width / 2, page.viewportSize().height / 2);
          await page.mouse.wheel(0, b.y + b.height - page.viewportSize().height / 2);
          await page.waitForFunction((w) => document.querySelector("#view-providers").scrollTop !== w, was);
          await still();
        }
        from = await box('.pv-glist > .row[data-id="spare-0"] .pv-handle');
        to = await box('.pv-glist > .row[data-id="relay-c"]');
        await page.mouse.move(from.x, from.y);
        await page.mouse.down();
        await page.mouse.move(from.x, from.y - 6, { steps: 3 });
        await page.locator(".row.provider.dragging").waitFor();
        await page.mouse.move(from.x, to.top + 4, { steps: 20 });
        await page.waitForFunction(() => document.querySelector(".pv-slot")?.nextElementSibling?.dataset.id === "relay-c");
        await page.waitForTimeout(300);
        await page.mouse.up();
        await page.waitForFunction(() => [...document.querySelectorAll('.pv-glist[data-group="g-relays"] > .row')].map((r) => r.dataset.id).join() === "spare-0,relay-c");
        await settled(() => s.groups().at(-1), ["New", []]);
        assert.equal(await page.locator('#view-providers [style*="transform"], .pv-slot, .dragging').count(), 0, "a slide or the slot was left behind");

        // only the groups and the order were posted
        assert.deepEqual([...new Set(s.posted.map((p) => p[0]))].sort(), ["/api/providers/arrange", "/api/providers/groups"]);
        await page.context().close();
        assert.deepEqual(errors, []);
      });
    }
  });
}
