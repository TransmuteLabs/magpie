const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { resolve } = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const assets = resolve(__dirname, "../assets");
const app = readFileSync(resolve(assets, "app.js"), "utf8");
const start = app.indexOf("let importApps");
const end = app.indexOf("// renderImport: what a magpie://import link", start);
assert(start >= 0 && end > start);
const moduleSource = readFileSync(resolve(assets, "importapps.js"), "utf8");

function fixture() {
  const reads = [];
  const context = vm.createContext({
    Set, view: "providers", importingApps: null, renderProviders() {},
    statusErr(error) { throw error; },
    api(path) {
      assert.equal(path, "importapps");
      return new Promise((resolve, reject) => reads.push({ resolve, reject }));
    },
  });
  vm.runInContext(moduleSource.replace(/^export /gm, "") + "\nthis.openDialog = openImportApps;", context);
  let loaded;
  const loading = new Promise(resolve => { loaded = resolve; });
  context.loadModule = () => loading;
  vm.runInContext(app.slice(start, end).replace('import("./importapps.js")', "loadModule()"), context);
  return { context, reads, loaded: () => loaded({ openImportApps: context.openDialog }) };
}

const sources = [{ id: "app", items: [{ ref: "first", fingerprint: "first" }, { ref: "latest", fingerprint: "latest" }] }];

test("latest cold import selection opens once after the module loads", async () => {
  const { context, reads, loaded } = fixture();
  const first = context.openImportApps(new Set(["first"]));
  const latest = context.openImportApps(new Set(["latest"]));
  loaded();
  await Promise.resolve();
  assert.equal(reads.length, 1);
  reads[0].resolve(sources);
  await Promise.all([first, latest]);
  assert.equal(context.importingApps.picks["app\nfirst"].on, false);
  assert.equal(context.importingApps.picks["app\nlatest"].on, true);
});

test("older import success or error cannot overwrite a reopened dialog", async () => {
  for (const failed of [false, true]) {
    const { context, reads } = fixture();
    const first = context.openDialog(new Set(["first"]));
    context.importingApps = null;
    const latest = context.openDialog(new Set(["latest"]));
    reads[1].resolve(sources);
    await latest;
    if (failed) reads[0].reject(new Error("stale error"));
    else reads[0].resolve(sources);
    await first;
    assert.equal(context.importingApps.error, undefined);
    assert.equal(context.importingApps.picks["app\nlatest"].on, true);
  }
});

test("cold import does not open after leaving Providers", async () => {
  const { context, reads, loaded } = fixture();
  const pending = context.openImportApps();
  context.view = "agents";
  loaded();
  await pending;
  assert.equal(reads.length, 0);
  assert.equal(context.importingApps, null);
});
