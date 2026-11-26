// Run with Node's test runner and Playwright on the module path; see README.md.
// A Discover card with an update out has Update as its button (Discord:
// 显示更新但是好像没有更新按钮; #1587): the card names the version it goes
// to, the button updates without opening the plugin's page, and goes once
// it's done.
// English and Chinese; the API is faked here.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const upgrades = [];
const { chromium, webkit } = require("playwright");

const assets = path.resolve(__dirname, "../assets");

function server(lang, failedRefresh = "") {
  const installed = [
    { spec: "opencode-copilot-auth", providers: ["GitHub Copilot"], version: "0.0.7", latest: "0.0.9" },
    { spec: "@magpie-community/opencode-zed-auth", providers: ["Zed"], version: "0.1.4", latest: "0.1.4",
      autoUpdated: { package: "@magpie-community/opencode-zed-auth", from: "0.1.3", to: "0.1.4", at: "2026-09-30T08:00:00Z" } },
  ];
  if (failedRefresh) installed.splice(0, installed.length, {
    spec: "sdk:fixture", ownName: "Fixture SDK", providers: [], version: "0.0.7", latest: "0.0.9",
    sdk: { api: "1.12", runtime: "process", checkable: true },
  });
  let upgraded = false;
  const waiting = () => installed.filter((e) => e.version !== e.latest).map((e) => ({ spec: e.spec, package: e.spec, version: e.version, latest: e.latest }));
  return async (route) => {
    const url = new URL(route.request().url());
    const json = (data) => route.fulfill({ json: data });
    if (upgraded && failedRefresh && url.pathname === "/api/" + failedRefresh) {
      return route.fulfill({ status: 503, json: { error: failedRefresh + " refresh unavailable" } });
    }
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: `window.bootPrefs = {lang:"${lang}",theme:"light",web:false};` });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json({ agents: [], profiles: [], settings: { lang, theme: "light" } });
    if (url.pathname === "/api/providers") return json({ providers: [], presets: [], excluded: [], gateway: { running: true, window: true }, plugins: [] });
    if (url.pathname === "/api/groups") return json({ groups: [], pools: [] });
    if (url.pathname === "/api/gateway/trace") return json({ routes: [] });
    if (url.pathname === "/api/plugins/updates") return json({ checked: "2026-10-01T00:00:00Z", waiting: waiting(), updated: [] });
    // the page asks for the market in parts (#488)
    if (url.pathname === "/api/plugins/market" || url.pathname === "/api/plugins" || url.pathname === "/api/plugins/listings") { const m = { listings: [{ package: "opencode-copilot-auth", name: "Copilot", icon: "copilot", providers: ["github-copilot"], community: true, summary: { en: "Copilot", zh: "Copilot" }, npm: { version: "0.0.9" } }], state: { bun: true, bunVersion: "1.3.0", plugins: installed } }; return json(url.pathname === "/api/plugins" ? m.state : url.pathname === "/api/plugins/listings" ? { listings: m.listings } : m); }
    if (url.pathname === "/api/plugins/upgrade") {
      assert.equal(route.request().method(), "POST");
      upgrades.push(JSON.parse(route.request().postData() || "{}"));
      installed[0].version = "0.0.9";
      upgraded = true;
      return json({});
    }
    if (url.pathname.startsWith("/api/")) return json({});
    if (!/^\/[\w./-]*$/.test(url.pathname) || url.host !== "magpie.test") return route.fulfill({ status: 404, body: "" });
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    try { await route.fulfill({ body: await fs.readFile(file), contentType }); } catch { await route.fulfill({ status: 404, body: "" }); }
  };
}

const L = {
  en: { button: "Update", title: "Update to v0.0.9" },
  zh: { button: "更新", title: "更新到 v0.0.9" },
};

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(engine + ": a card's Update button updates the plugin", async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    for (const lang of ["en", "zh"]) {
      await t.test(lang, async () => {
        const w = L[lang];
        upgrades.length = 0;
        const page = await (await browser.newContext({ viewport: { width: 980, height: 820 } })).newPage();
        page.setDefaultTimeout(5000);
        page.setDefaultNavigationTimeout(60000);
        const errors = [];
        page.on("pageerror", (e) => errors.push(e.message));
        await page.route("**/*", server(lang));
        await page.goto("http://magpie.test/?view=plugins");
        const card = page.locator('#view-plugins .pm-card[data-pkg="opencode-copilot-auth"]').first();
        const up = card.locator("button.pm-act.pm-up");
        await up.waitFor();
        assert.equal((await up.textContent()).trim(), w.button);
        assert.equal(await up.getAttribute("title"), w.title);
        assert.equal((await card.locator(".pm-ver").textContent()).trim(), "v0.0.7 → v0.0.9");
        await up.click();
        await page.waitForFunction(() => !document.querySelector('#view-plugins .pm-card[data-pkg="opencode-copilot-auth"] .pm-act.pm-up'));
        assert.equal(upgrades.length, 1);
        assert.equal(upgrades[0].package || upgrades[0].spec || upgrades[0].pkg, "opencode-copilot-auth");
        // it updated, and didn't open the plugin's page
        assert.equal(await page.locator(".pm-detail").count(), 0);
        assert.deepEqual(errors, []);
      });
    }
  });
}

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  test(engine + ": SDK Update uses the refreshed installed version", async (t) => {
    const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
    t.after(() => browser.close());
    for (const unavailable of ["plugins", "providers"]) {
      await t.test(unavailable + " refresh failed", async (t) => {
        upgrades.length = 0;
        const context = await browser.newContext({ viewport: { width: 980, height: 820 } });
        t.after(() => context.close());
        const page = await context.newPage();
        page.setDefaultTimeout(5000);
        await page.route("**/*", server("en", unavailable));
        await page.goto("http://magpie.test/?view=plugins");
        const view = page.locator("#view-plugins");
        await view.locator('.lib-tabs [data-sub="installed"]').click();
        const row = view.locator(".pm-row", { hasText: "Fixture SDK" });
        const update = row.getByRole("button", { name: "Update", exact: true });
        const [upgrade, failed] = await Promise.all([
          page.waitForResponse((r) => new URL(r.url()).pathname === "/api/plugins/upgrade" && r.request().method() === "POST"),
          page.waitForResponse((r) => new URL(r.url()).pathname === "/api/" + unavailable && r.status() === 503),
          update.click(),
        ]);
        assert.equal(upgrade.status(), 200);
        assert.equal(failed.status(), 503);
        assert.deepEqual(upgrades, [{ spec: "sdk:fixture" }]);

        if (unavailable === "plugins") {
          await page.waitForFunction(() => document.querySelector("#status.err")?.textContent.includes("plugins refresh unavailable"));
          assert.equal(await row.locator(".pm-ver").textContent(), "v0.0.7");
          assert.equal(await update.count(), 1);
        } else {
          await page.waitForFunction(() => document.querySelector("#status.ok")?.textContent === "Fixture SDK updated to v0.0.9");
          assert.equal(await row.locator(".pm-ver").textContent(), "v0.0.9");
          assert.equal(await update.count(), 0);
        }
      });
    }
  });
}
