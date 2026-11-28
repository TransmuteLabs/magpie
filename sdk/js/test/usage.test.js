import assert from "node:assert/strict";
import { test } from "node:test";
import { validateUsageResult, parseUsageRevision } from "../index.js";

test("usage revision and applicability require 1.4 without weakening unknown freshness", () => {
  const manifest = { contract: { version: { major: 1, minor: 4 } } };
  const value = { revision: "1", windows: [{ name: "ordinary", used: 100, notModels: ["model-OffPeak"] }, { name: "mcp", unknown: true, aside: true }] };
  assert.equal(validateUsageResult(manifest, value), true);
  assert.equal(validateUsageResult(manifest, { ...value, readDeferred: true }), false);
  assert.equal(validateUsageResult(manifest, { windows: [{ name: "quota", unknown: true }] }), false);
  assert.throws(() => parseUsageRevision("01"));
  assert.throws(() => validateUsageResult({ contract: { version: { major: 1, minor: 3 } } }, value));
  assert.throws(() => validateUsageResult(manifest, { windows: [{ name: "quota", used: 2, models: ["a"], notModels: ["b"] }] }));
  for (const value of [
    { revision: null },
    { revision: "" },
    { windows: [{ name: "quota", used: 1, aside: null }] },
    { windows: [{ name: "quota", used: 1, asOf: -1 }] },
  ]) assert.throws(() => validateUsageResult(manifest, value));
});

test("usage timestamps fit the host's RFC 3339 year range", () => {
  const manifest = { contract: { version: { major: 1, minor: 4 } } };
  const lastMillisecond = Date.parse("9999-12-31T23:59:59.999Z");
  const window = { name: "quota", used: 12 };
  for (const usageAt of [
    value => ({ asOf: value, windows: [window] }),
    value => ({ windows: [{ ...window, asOf: value }] }),
    value => ({ windows: [{ ...window, resetsAt: value }] }),
  ]) {
    assert.doesNotThrow(() => validateUsageResult(manifest, usageAt(0)));
    assert.doesNotThrow(() => validateUsageResult(manifest, usageAt(lastMillisecond)));
    assert.throws(() => validateUsageResult(manifest, usageAt(null)));
    assert.throws(() => validateUsageResult(manifest, usageAt(-1)));
    assert.throws(() => validateUsageResult(manifest, usageAt(lastMillisecond + 1)));
  }
});

test("state CAS requires SDK 1.21 and fresh ordinary usage", () => {
  const validate = (minor, value) => validateUsageResult({ contract: { version: { major: 1, minor } } }, value);
  const current = { windows: [{ name: "quota", used: 10 }] };
  const stateCas = { key: "quota", version: "0", value: { used: 10 } };
  assert.equal(validate(21, { ...current, stateCas }), true);
  assert.equal(validate(22, { ...current, stateCas: { key: "quota", value: null } }), true);
  assert.throws(() => validate(20, { ...current, stateCas }));
  for (const value of [
    { ...current, stateCas: null },
    { ...current, stateCas: { key: "", value: null } },
    { ...current, stateCas: { ...stateCas, version: "01" } },
    { ...current, stateCas: { key: "quota" } },
    { ...current, stateCas: { ...stateCas, value: "é".repeat(1 << 19) } },
    { ...current, stateCas, asOf: 1 },
    { ...current, stateCas, readDeferred: true },
    { stateCas, windows: [{ name: "hint", aside: true, used: 10 }] },
  ]) assert.throws(() => validate(22, value));
});

test("state checks require SDK 1.22 and are exclusive with state CAS", () => {
  const validate = (minor, value) => validateUsageResult({ contract: { version: { major: 1, minor } } }, value);
  const current = { windows: [{ name: "quota", used: 10 }] };
  const stateCheck = { key: "quota", version: "0" };
  assert.equal(validate(22, { ...current, stateCheck }), true);
  assert.equal(validate(22, { ...current, stateCheck: { key: "quota", version: "18446744073709551615" } }), true);
  assert.equal(validate(22, { ...current, stateCheck, asOf: 1 }), false);
  assert.throws(() => validate(21, { ...current, stateCheck }));
  for (const value of [
    { ...current, stateCheck: null },
    { ...current, stateCheck: { ...stateCheck, key: 1 } },
    { ...current, stateCheck: { ...stateCheck, version: "" } },
    { ...current, stateCheck: { ...stateCheck, version: "18446744073709551616" } },
    { ...current, stateCheck, stateCas: { key: "quota", value: 1 } },
    { ...current, stateCheck, readDeferred: true },
    { ...current, stateCheck, error: "reading failed" },
  ]) assert.throws(() => validate(22, value));
});
