// Run with Node's test runner and Playwright on the module path; see README.md.
// C33 browser regression: verify that distinct paid windows, separate free-pool
// limits, unknown/unreported free-limit rows, expired cached windows, and
// scoped paid-only vs whole-account caps render accurately across Usage (cards
// and table, used and left modes) and Providers views in Chromium and WebKit.
const assert = require("node:assert/strict");
const fs = require("node:fs/promises");
const path = require("node:path");
const { test } = require("node:test");
const { chromium, webkit } = require("playwright");

const assets = path.resolve(__dirname, "../assets");
const inHours = (h) => new Date(Date.now() + h * 3600e3 + 60e3).toISOString();
const hoursAgo = (h) => new Date(Date.now() - h * 3600e3).toISOString();

const WORDS = {
  en: {
    totalCredits: "Total credits",
    freeTokens: "Free model tokens",
    creditsUnit: "credits",
    tokensUnit: "tokens",
    unknown: "No allowance reported",
    resetPassed: "Reset time passed",
    expiredStale: "A cached window has expired; current allowance is unknown",
    table: "Table",
    scopedCap: "Total credits at its cap · back ",
    freeScopedCap: "Free model tokens at its cap · back ",
    scopedTip: "other models still use this account",
    paidCap: "Paid models at its cap · back ",
    paidTip: "free models still use this key",
    wholeCap: "At its cap · back ",
  },
  zh: {
    totalCredits: "积分合计",
    freeTokens: "免费模型 token",
    creditsUnit: "积分",
    tokensUnit: "token",
    unknown: "暂无额度数据",
    resetPassed: "重置时间已过",
    expiredStale: "缓存中有窗口已过期，其当前额度未知",
    table: "表格",
    scopedCap: "Total credits已达上限 · ",
    freeScopedCap: "Free model tokens已达上限 · ",
    scopedTip: "其他模型仍用此账号",
    paidCap: "付费模型已达上限 · ",
    paidTip: "免费模型仍用这个密钥",
    wholeCap: "已达上限 · ",
  },
};

function usageQuotasFixture() {
  return [
    {
      // Paid credits pool alongside a separate daily free-model token pool.
      provider: "codearts",
      name: "CodeArts",
      user: "alice@codearts.test",
      windows: [
        {
          name: "Total credits",
          used: 90,
          amount: 900,
          limit: 1000,
          unit: "credits",
          resetsAt: inHours(72),
          capped: true,
          capsSome: true,
        },
        {
          name: "Free model tokens",
          used: 40,
          amount: 400000,
          limit: 1000000,
          unit: "tokens",
          resetsAt: inHours(6),
          aside: true,
          capped: true,
          capsSome: true,
        },
      ],
    },
    {
      // Paid pool with a companion free-model row whose limit is unknown/unreported.
      provider: "workbuddy",
      name: "WorkBuddy",
      user: "bob@workbuddy.test",
      windows: [
        {
          name: "Total credits",
          used: 65,
          amount: 650,
          limit: 1000,
          unit: "credits",
          resetsAt: inHours(48),
          capped: true,
          capsSome: true,
        },
        {
          name: "Free model tokens",
          used: 0,
          text: true,
          unknown: true,
          aside: true,
        },
      ],
    },
    {
      // Paid-only adapter excluding free models via notModels, with an expired cached window.
      provider: "go",
      name: "OpenCode Go",
      user: "carol@go.test",
      asOf: hoursAgo(2),
      readError: "429 Too Many Requests",
      windows: [
        {
          name: "Month",
          used: 80,
          resetsAt: hoursAgo(1),
          capped: true,
          capsSome: true,
        },
      ],
    },
  ];
}

function providersFixture() {
  return {
    providers: [
      {
        id: "codearts",
        name: "CodeArts",
        icon: "generic",
        chat: "",
        responses: "",
        anthropic: "",
        catalog: "",
        models: [
          { id: "glm-5.3-flash", name: "GLM-5.3 Flash", on: true },
          { id: "glm-5.3-flash:benefit", name: "GLM-5.3 Flash (Benefit)", on: true },
        ],
        agents: [],
        fallback: [],
        headers: {},
        keyList: [],
        proxy: "",
        account: {
          agent: "codearts",
          agentName: "CodeArts",
          user: "alice@codearts.test",
          plan: "PRO",
          logins: [
            { user: "alice@codearts.test", plan: "PRO", active: true, on: true },
            { user: "spare@codearts.test", plan: "PRO", on: true },
          ],
        },
        accountCaps: { "alice@codearts.test": 80 },
        accountWindowCaps: { "spare@codearts.test": { "free-tokens": 80 } },
      },
      {
        id: "go",
        name: "OpenCode Go",
        icon: "generic",
        chat: "https://opencode.ai/zen/go/v1",
        responses: "",
        anthropic: "",
        catalog: "",
        models: [
          { id: "glm-5.3", name: "GLM-5.3", on: true },
          { id: "hy4-flash-free", name: "Hy4 Flash Free", on: true },
        ],
        agents: [],
        fallback: [],
        headers: {},
        key: { set: true, masked: "sk-…one" },
        accountCaps: { k1: 80, k2: 80 },
        keyList: [
          {
            id: "k1",
            name: "Paid capped key",
            masked: "sk-…one",
            on: true,
            usageCap: true,
            capHeld: { used: 90, cap: 80, back: inHours(3), free: ["hy4-flash-free"] },
          },
          {
            id: "k2",
            name: "Whole capped key",
            masked: "sk-…two",
            on: true,
            usageCap: true,
            capHeld: { used: 90, cap: 80, back: inHours(3) },
          },
        ],
        balanceToken: { takes: false, set: false },
        proxy: "",
      },
    ],
    sdkSubscriptions: [{ id: "codearts", name: "CodeArts", icon: "generic" }],
    presets: [],
    excluded: [],
    gateway: { running: true, window: true },
  };
}

function loginUsageFixture() {
  return {
    "alice@codearts.test": {
      provider: "codearts",
      windows: [
        {
          name: "Total credits",
          used: 90,
          amount: 900,
          limit: 1000,
          unit: "credits",
          resetsAt: inHours(3),
          capped: true,
          capsSome: true,
        },
        {
          name: "Free model tokens",
          used: 0,
          text: true,
          unknown: true,
          aside: true,
        },
      ],
    },
    "spare@codearts.test": {
      provider: "codearts",
      windows: [
        {
          name: "Total credits",
          used: 20,
          amount: 200,
          limit: 1000,
          unit: "credits",
          resetsAt: inHours(3),
          capped: true,
          capsSome: true,
        },
        {
          name: "Free model tokens",
          used: 95,
          amount: 950000,
          limit: 1000000,
          unit: "tokens",
          resetsAt: inHours(6),
          aside: true,
          capped: true,
          capsSome: true,
          capId: "free-tokens",
          ownCap: true,
        },
      ],
    },
  };
}

function serve(lang, quotaLeft, foreign) {
  const settings = { lang, theme: "light", quotaLeft, currency: "usd" };
  const providers = providersFixture();
  const quotas = usageQuotasFixture();
  const loginUsage = loginUsageFixture();
  return async (route) => {
    const url = new URL(route.request().url());
    if (url.origin !== "http://magpie.test") {
      foreign.push(url.href);
      return route.abort("blockedbyclient");
    }
    const json = (data) => route.fulfill({ json: data });
    if (url.pathname === "/boot.js") {
      return route.fulfill({
        contentType: "text/javascript",
        body: `window.bootPrefs = {lang:${JSON.stringify(lang)},theme:"light",web:true};`,
      });
    }
    if (url.pathname === "/wails/runtime.js") {
      return route.fulfill({ contentType: "text/javascript", body: "export const Window = {};" });
    }
    if (url.pathname === "/api/state") return json({ agents: [], profiles: [], settings });
    if (url.pathname === "/api/settings") return json(settings);
    if (url.pathname === "/api/providers") return json(providers);
    if (url.pathname === "/api/usage/quotas") return json(quotas);
    if (url.pathname === "/api/usage/quotas/history") return json([]);
    if (url.pathname === "/api/usage") return json({ days: [] });
    if (url.pathname === "/api/login/usage") {
      return json(url.searchParams.get("agent") === "codearts" ? loginUsage : {});
    }
    if (url.pathname === "/api/lanes") return json({});
    if (url.pathname === "/api/groups") return json({ groups: [], models: [] });
    if (url.pathname === "/api/plugins") return json({ plugins: [] });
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

const engines = process.env.BROWSER ? [process.env.BROWSER] : ["chromium", "webkit"];

for (const engine of engines) {
  for (const lang of ["en", "zh"]) {
    const w = WORDS[lang];

    test(`${engine} ${lang}: Usage cards and table separate paid, free-pool, unknown, and expired quota states`, async (t) => {
      const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
      t.after(() => browser.close());

      for (const [width, quotaLeft] of [[900, false], [420, true]]) {
        const page = await browser.newPage({ viewport: { width, height: 860 }, reducedMotion: "reduce" });
        page.setDefaultTimeout(10000);
        page.setDefaultNavigationTimeout(60000);
        const errors = [];
        const foreign = [];
        page.on("pageerror", (e) => errors.push(e.message));
        await page.route("**/*", serve(lang, quotaLeft, foreign));
        await page.goto("http://magpie.test/?view=usage&tab=usage");

        const codeArtsCard = page.locator(".subscription-card", { hasText: "CodeArts" });
        const workBuddyCard = page.locator(".subscription-card", { hasText: "WorkBuddy" });
        const goCard = page.locator(".subscription-card", { hasText: "OpenCode Go" });
        await codeArtsCard.locator(".quota").nth(1).waitFor();
        await workBuddyCard.locator(".quota").nth(1).waitFor();
        await goCard.locator(".quota").first().waitFor();

        // Card 1: distinct paid and free-model windows with separate counts, percentages, bars, and resets.
        const caRows = codeArtsCard.locator(".quota");
        assert.equal(await caRows.count(), 2);
        assert.equal((await caRows.nth(0).locator(".quota-name").textContent()).trim(), w.totalCredits);
        assert.equal((await caRows.nth(1).locator(".quota-name").textContent()).trim(), w.freeTokens);
        const caPaidText = (await caRows.nth(0).locator(".quota-n").textContent()).trim();
        const caFreeText = (await caRows.nth(1).locator(".quota-n").textContent()).trim();
        assert.ok(caPaidText.startsWith(`${quotaLeft ? "100" : "900"} / 1,000 ${w.creditsUnit}`), caPaidText);
        assert.ok(caPaidText.includes(quotaLeft ? "10%" : "90%"), caPaidText);
        assert.ok(caFreeText.startsWith(`${quotaLeft ? "600,000" : "400,000"} / 1,000,000 ${w.tokensUnit}`), caFreeText);
        assert.ok(caFreeText.includes(quotaLeft ? "60%" : "40%"), caFreeText);
        assert.equal(await caRows.nth(0).locator(".quota-track").count(), 1);
        assert.equal(await caRows.nth(1).locator(".quota-track").count(), 1);
        assert.equal(await caRows.nth(0).locator(".quota-track i").evaluate((e) => e.style.width), quotaLeft ? "10%" : "90%");
        assert.equal(await caRows.nth(1).locator(".quota-track i").evaluate((e) => e.style.width), quotaLeft ? "60%" : "40%");
        assert.ok((await caRows.nth(0).locator(".quota-reset").textContent()).trim().length > 0);
        assert.ok((await caRows.nth(1).locator(".quota-reset").textContent()).trim().length > 0);

        // Card 2: paid window has bar+percent while unknown free-model limit shows text only without bar or fabricated zero.
        const wbRows = workBuddyCard.locator(".quota");
        assert.equal(await wbRows.count(), 2);
        assert.equal((await wbRows.nth(0).locator(".quota-name").textContent()).trim(), w.totalCredits);
        assert.equal((await wbRows.nth(1).locator(".quota-name").textContent()).trim(), w.freeTokens);
        const wbPaidText = (await wbRows.nth(0).locator(".quota-n").textContent()).trim();
        assert.ok(wbPaidText.startsWith(`${quotaLeft ? "350" : "650"} / 1,000 ${w.creditsUnit}`), wbPaidText);
        assert.equal(await wbRows.nth(0).locator(".quota-track").count(), 1);
        const wbUnknownText = (await wbRows.nth(1).locator(".quota-n").textContent()).trim();
        assert.equal(wbUnknownText, w.unknown);
        assert.ok(!wbUnknownText.includes("%") && !wbUnknownText.includes("/"), wbUnknownText);
        assert.equal(await wbRows.nth(1).locator(".quota-track").count(), 0, "unknown free-limit row must omit progress bar");

        // Card 3: paid-only adapter with expired cached reading surfaces stale unknown note and keeps single paid row.
        assert.equal(await goCard.locator(".quota").count(), 1);
        const goReset = (await goCard.locator(".quota-reset").textContent()).trim();
        assert.ok(goReset.includes(w.resetPassed), goReset);
        const goStale = (await goCard.locator(".quota-read.stale").textContent()).trim();
        assert.ok(goStale.includes(w.expiredStale), goStale);

        // Table view keeps paid/free bars distinct and omits bar + percentage for the unknown free-model cell.
        await page.locator("#quotaView .opt", { hasText: w.table }).click();
        const table = page.locator("table.qt");
        await table.locator("tbody tr").nth(2).waitFor();
        const wbTr = table.locator("tbody tr", { hasText: "WorkBuddy" });
        const wbCells = wbTr.locator(".qt-win");
        assert.equal(await wbCells.count(), 2);
        const cellInfo = await wbCells.evaluateAll((els) =>
          els.map((el) => ({
            text: el.querySelector(".qt-n")?.textContent?.trim() || "",
            bars: el.querySelectorAll(".quota-track").length,
          })),
        );
        const unknownCell = cellInfo.find((c) => c.text === w.unknown);
        const paidCell = cellInfo.find((c) => c.text === (quotaLeft ? "35%" : "65%"));
        assert.ok(paidCell && paidCell.bars === 1, JSON.stringify(cellInfo));
        assert.ok(unknownCell && unknownCell.bars === 0 && !unknownCell.text.includes("%"), JSON.stringify(cellInfo));

        const caTr = table.locator("tbody tr", { hasText: "CodeArts" });
        const caCellBars = await caTr.locator(".qt-win .quota-track").count();
        assert.equal(caCellBars, 2);

        const goTr = table.locator("tbody tr", { hasText: "OpenCode Go" });
        const goTableReset = (await goTr.locator(".qt-reset").textContent()).trim();
        assert.ok(goTableReset.includes(w.resetPassed), goTableReset);

        assert.equal(
          await page.evaluate(() => document.scrollingElement.scrollWidth <= innerWidth + 1),
          true,
          `horizontal overflow at ${width}px`,
        );
        assert.deepEqual(foreign, []);
        assert.deepEqual(errors, []);
        await page.close();
      }
    });

    test(`${engine} ${lang}: Providers view separates scoped paid caps, unknown free rows, and whole-account holds`, async (t) => {
      const browser = await (engine === "webkit" ? webkit.launch() : chromium.launch({ channel: "chromium" }));
      t.after(() => browser.close());

      for (const width of [900, 420]) {
        const page = await browser.newPage({ viewport: { width, height: 860 }, reducedMotion: "reduce" });
        page.setDefaultTimeout(10000);
        page.setDefaultNavigationTimeout(60000);
        const errors = [];
        const foreign = [];
        page.on("pageerror", (e) => errors.push(e.message));
        await page.route("**/*", serve(lang, false, foreign));
        await page.goto("http://magpie.test/?view=providers");

        // Subscription provider: paid window capped with capsSome=true while free-model row is unknown.
        await page.locator(".row.provider", { hasText: "CodeArts" }).first().click();
        await page.locator('.editor .accts .acc[data-account-id="alice@codearts.test"] .aq-w').nth(1).waitFor();
        const alice = page.locator('.editor .accts .acc[data-account-id="alice@codearts.test"]');
        const spare = page.locator('.editor .accts .acc[data-account-id="spare@codearts.test"]');

        const aliceHeld = alice.locator(".acap-held");
        assert.equal(await aliceHeld.count(), 1);
        const aliceHeldText = (await aliceHeld.textContent()).trim();
        assert.ok(aliceHeldText.startsWith(w.scopedCap), aliceHeldText);
        const aliceHeldTip = await aliceHeld.getAttribute("title");
        assert.ok(aliceHeldTip.includes(w.scopedTip), aliceHeldTip);

        // Alice's unknown free-model row renders unknown text with zero meter track and zero cap mark.
        const aliceWindows = alice.locator(".aq-w");
        assert.equal(await aliceWindows.count(), 2);
        assert.equal(await aliceWindows.nth(0).locator(".aq-track").count(), 1);
        assert.equal(await aliceWindows.nth(0).locator(".aq-cap").count(), 1);
        assert.equal(await aliceWindows.nth(1).locator(".aq-track").count(), 0);
        assert.equal(await aliceWindows.nth(1).locator(".aq-cap").count(), 0);
        assert.equal((await aliceWindows.nth(1).locator("b").textContent()).trim(), w.unknown);

        // Spare's free-model pool is capped via its own window cap while paid credits stay open.
        const spareHeld = spare.locator(".acap-held");
        assert.equal(await spareHeld.count(), 1);
        const spareHeldText = (await spareHeld.textContent()).trim();
        assert.ok(spareHeldText.startsWith(w.freeScopedCap), spareHeldText);
        const spareHeldTip = await spareHeld.getAttribute("title");
        assert.ok(spareHeldTip.includes(w.scopedTip), spareHeldTip);
        const spareWindows = spare.locator(".aq-w");
        assert.equal(await spareWindows.count(), 2);
        assert.equal(await spareWindows.nth(0).locator(".aq-cap").count(), 0);
        assert.equal(await spareWindows.nth(1).locator(".aq-cap").count(), 1);

        // Key-based provider: paid-capped key serving free models stays undimmed and names free model; whole-capped key dims.
        await page.keyboard.press("Escape");
        await page.locator("#modal").waitFor({ state: "hidden" });
        await page.locator(".row.provider", { hasText: "OpenCode Go" }).first().click();
        await page.locator('.editor .accts .acc[data-account-id="k1"] .key-cap-line').waitFor();
        const k1 = page.locator('.editor .accts .acc[data-account-id="k1"]');
        const k2 = page.locator('.editor .accts .acc[data-account-id="k2"]');
        const k1Text = (await k1.locator(".key-cap-line").textContent()).trim();
        assert.ok(k1Text.startsWith(w.paidCap), k1Text);
        const k1Tip = await k1.locator(".key-cap-line span").first().getAttribute("title");
        assert.ok(k1Tip.includes("hy4-flash-free") && k1Tip.includes(w.paidTip), k1Tip);
        assert.equal(await k1.evaluate((e) => e.classList.contains("resting")), false);

        const k2Text = (await k2.locator(".key-cap-line").textContent()).trim();
        assert.ok(k2Text.startsWith(w.wholeCap), k2Text);
        assert.equal(await k2.evaluate((e) => e.classList.contains("resting")), true);

        assert.equal(
          await page.evaluate(() => document.scrollingElement.scrollWidth <= innerWidth + 1),
          true,
          `horizontal overflow at ${width}px`,
        );
        assert.deepEqual(foreign, []);
        assert.deepEqual(errors, []);
        await page.close();
      }
    });
  }
}
