// Run with Node's test runner and Playwright on the module path; see README.md.
// Codex's scope choices and refusal use the page's language. The agent
// menu lets the reader change scope after disconnecting. The API is faked.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.resolve(__dirname, "../assets");
const REFUSED = "disconnect Codex from magpie first, then change what it applies to";
const models = ["gpt-5.4", "magpie/relay/m1"].map((m) => ({ value: m, label: "Label " + m, ...(m.startsWith("magpie/") ? { ref: "relay/m1" } : {}) }));
const scopes = [
  { value: "", label: "All of Codex" },
  { value: "profile", label: "codex -p magpie only", note: "magpie writes magpie.config.toml and nothing else; plain codex keeps its own provider and models" },
];
const fresh = () => ({
  agents: [
    { id: "codex", name: "Codex", icon: "generic", path: "/fixture/.codex/config.toml", wired: true, fields: [
      { key: "model", label: "model", value: "magpie/relay/m1", options: models },
      { key: "scope", label: "applies to", value: "", options: scopes },
    ] },
  ],
  profiles: [],
});

function server(lang, posts) {
  let cur = fresh();
  const with_ = (extra) => ({ ...cur, settings: { lang, theme: "light" }, ...extra });
  return async (route) => {
    const req = route.request(), url = new URL(req.url());
    const json = (data, status = 200) => route.fulfill({ status, json: data });
    if (url.pathname === "/boot.js") return route.fulfill({ contentType: "text/javascript", body: `window.bootPrefs = {lang:"${lang}",theme:"light",web:true};` });
    if (url.pathname === "/wails/runtime.js") return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    if (url.pathname === "/api/state") return json(with_());
    if (url.pathname === "/api/agents/disconnect/codex") {
      cur.agents[0].wired = false;
      cur.agents[0].fields[0].value = "gpt-5.4";
      return json(with_());
    }
    if (url.pathname === "/api/set") {
      const body = req.postDataJSON();
      posts.push(body);
      const a = cur.agents[0];
      if (a.wired || body.field !== "scope" || body.value !== "profile") return json({ error: REFUSED }, 400);
      a.path = "/fixture/.codex/magpie.config.toml";
      a.fields[1].value = "profile";
      return json(with_());
    }
    if (url.pathname === "/api/usage/quotas") return json([]);
    if (url.pathname === "/api/groups") return json({ groups: [] });
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
    if (url.pathname === "/api/agents/cli") return json({ agents: {}, pending: false });
    if (url.pathname === "/api/providers") return json({ providers: [], presets: [], excluded: [], gateway: { running: true, window: true } });
    if (url.pathname.startsWith("/api/")) return json({});
    const file = path.join(assets, url.pathname === "/" ? "index.html" : url.pathname);
    const contentType = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml", ".png": "image/png" }[path.extname(file)];
    await route.fulfill({ body: await fs.readFile(file), contentType });
  };
}

const words = {
  en: { all: "All of Codex", only: "codex -p magpie only", refused: REFUSED },
  zh: { all: "整个 Codex", only: "仅 codex -p magpie", refused: "先断开 Codex 与 magpie 的连接，再更改适用范围" },
  "zh-TW": { all: "整個 Codex", only: "僅 codex -p magpie", refused: "先中斷 Codex 與 magpie 的連線，再變更適用範圍" },
  ja: { all: "Codex 全体", only: "codex -p magpie のみ", refused: "適用範囲を変えるには、先に Codex を magpie から切断してください" },
  de: { all: "Ganz Codex", only: "Nur codex -p magpie", refused: "Trenne Codex zuerst von magpie und ändere dann, wofür es gilt" },
};
const row = '.row.agent[data-id="codex"]';

for (const engine of (process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"])) {
  for (const lang of Object.keys(words)) {
    const w = words[lang];
    test(`${engine} ${lang}: Codex's scope can be chosen after disconnect in the page's language`, async (t) => {
      const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
      t.after(() => browser.close());
      const page = await (await browser.newContext({ viewport: { width: 980, height: 720 }, reducedMotion: "reduce" })).newPage();
      page.setDefaultTimeout(5000);
      page.setDefaultNavigationTimeout(60000);
      const errors = [], posts = [], dialogs = [];
      page.on("pageerror", (e) => errors.push(e.message));
      page.on("dialog", (d) => { dialogs.push(d.message()); d.dismiss(); });
      await page.route("**/*", server(lang, posts));
      await page.goto("http://magpie.test/?view=agents");
      await page.locator(row).waitFor();

      // the connected row opened, applies to among its settings
      await page.locator(`${row} .ag-link`).click();
      const scope = page.locator(`${row} .field[data-key="scope"]`);
      await scope.waitFor();
      assert.equal((await scope.locator(".v").textContent()).trim(), w.all);

      // its picker lists both choices in the page's language
      await scope.click();
      const items = page.locator("#list li");
      await items.first().waitFor();
      assert.deepEqual((await items.locator(".v").allTextContents()).map((s) => s.trim()), [w.all, w.only]);
      await items.filter({ hasText: w.only }).click();
      await page.waitForFunction((want) => (document.querySelector("#status")?.textContent || "").includes(want), w.refused);
      assert.deepEqual(posts, [{ agent: "codex", field: "scope", value: "profile" }]);
      assert.equal((await scope.locator(".v").textContent()).trim(), w.all);

      const agentRow = page.locator(row);
      await agentRow.locator(".ag-conn").click();
      await page.locator(".disconnect-ask button.primary").click();
      await agentRow.locator(".ag-link").waitFor({ state: "hidden" });
      await page.locator('.agent-more[aria-expanded="false"]').click();
      await agentRow.locator(".ag-handle").click();
      const menu = page.getByRole("menu");
      const label = await page.evaluate(() => t("applies to"));
      await menu.getByRole("menuitem", { name: label, exact: true }).click();
      await items.filter({ hasText: w.only }).click();
      await page.waitForFunction((want) => (document.querySelector("#status")?.textContent || "").includes(want), w.only);
      assert.deepEqual(posts, Array(2).fill({ agent: "codex", field: "scope", value: "profile" }));
      await agentRow.locator(".ag-link").waitFor({ state: "hidden" });

      assert.deepEqual(dialogs, [], "no native dialog");
      assert.deepEqual(errors, []);
    });
  }
}
