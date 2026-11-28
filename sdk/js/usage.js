import { Buffer } from "node:buffer";
import { SDKError } from "./bytes.js";
import { stringifyJSON } from "./manifest.js";
import { validateRichQuotaWindow } from "./rich-quota.js";

const object = value => value !== null && typeof value === "object" && !Array.isArray(value);
const invalid = () => { throw new SDKError("invalid_params", "Invalid usage result or applicability"); };
const validTimestamp = value => value === undefined || Number.isSafeInteger(value) && value >= 0 && value <= 253402300799999;

export function parseUsageRevision(value) {
  if (typeof value !== "string" || !/^(0|[1-9][0-9]*)$/.test(value) || value.length > 20 || BigInt(value) > 18446744073709551615n) invalid();
  return BigInt(value);
}

export function validateUsageResult(manifest, value) {
  if (!object(value) || value.windows !== undefined && (!Array.isArray(value.windows) || value.windows.length > 1024)) invalid();
  if (!validTimestamp(value.asOf)) invalid();
  if (Object.hasOwn(value, "revision")) {
    if (manifest.contract.version.minor < 4) invalid();
    parseUsageRevision(value.revision);
  }
  const hasCAS = Object.hasOwn(value, "stateCas");
  if (Object.hasOwn(value, "stateCheck")) {
    const check = value.stateCheck;
    if (manifest.contract.version.minor < 22 || !object(check) ||
        typeof check.key !== "string" || !check.key || hasCAS || value.readDeferred || value.error) invalid();
    parseUsageRevision(check.version);
  }
  let fresh = !value.error && !value.asOf && !value.readDeferred, ordinary = false;
  for (const window of value.windows ?? []) {
    if (!object(window) || typeof window.name !== "string" || !window.name) invalid();
    validateRichQuotaWindow(manifest, window);
    if (manifest.contract.version.minor < 4 && ["models", "notModels", "aside"].some(key => Object.hasOwn(window, key))) invalid();
    if (window.aside !== undefined && typeof window.aside !== "boolean") invalid();
    if (!validTimestamp(window.asOf) || !validTimestamp(window.resetsAt)) invalid();
    for (const key of ["models", "notModels"]) {
      const models = window[key] ?? [];
      if (!Array.isArray(models) || models.length > 1024 || models.some(model =>
        typeof model !== "string" || !model || new TextEncoder().encode(model).length > 300 || /[\s\p{Cc}]/u.test(model))
        || new Set(models.map(model => model.toLowerCase())).size !== models.length) invalid();
    }
    if (window.models?.length && window.notModels?.length) invalid();
    const unknown = window.unknown || window.error || window.used === undefined || window.used === null;
    if (!unknown && (typeof window.used !== "number" || !Number.isFinite(window.used) || window.used < 0 || window.used > 100)) invalid();
    if (!window.aside) {
      ordinary = true;
      fresh = fresh && !unknown && !window.asOf;
    }
  }
  const authoritative = Boolean(fresh && ordinary);
  if (hasCAS) {
    const cas = value.stateCas;
    if (manifest.contract.version.minor < 21 || !authoritative ||
        !object(cas) || typeof cas.key !== "string" || !cas.key) invalid();
    if (cas.version != null && cas.version !== "") parseUsageRevision(cas.version);
    let encoded;
    try { encoded = stringifyJSON(cas.value); } catch { invalid(); }
    if (encoded === undefined || Buffer.byteLength(encoded) > (1 << 20)) invalid();
  }
  return authoritative;
}
