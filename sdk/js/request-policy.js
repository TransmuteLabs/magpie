import { SDKError } from "./bytes.js";

const namedStep = value => typeof value === "string" && value.length <= 128 && /^[a-z0-9][a-z0-9._-]*$/.test(value);

export const inferenceHandoffCode = "inference_unpublished_timeout";
const inferenceTimeoutMessage = "inference transport timed out before response headers";
export const inferenceInterruptedHandoffCode = "inference_unpublished_interrupted";
const inferenceInterruptedMessage = "inference reply ended before any output was relayed";
class InferenceTransportTimeout extends Error {}
const inferenceDeadlines = new WeakSet();

// Only a timer created here can attest to expiry when fetch returns an opaque DOMException.
export function inferenceTransportDeadline(timeoutMs) {
  const deadline = AbortSignal.timeout(timeoutMs);
  inferenceDeadlines.add(deadline);
  return deadline;
}

// Call in the catch around the selected transport's fetch only. A fetch wrapper
// can carry Undici's phase-specific error as its immediate cause. A portable
// transport deadline can also prove itself by its exact rejection reason.
export function markInferenceTransportTimeout(signal, response, error, transportDeadline) {
  if (signal?.aborted !== false || response != null || !(error instanceof Error) || error.name === "AbortError") return error;
  const transportError = error instanceof TypeError && error.cause instanceof Error ? error.cause : error;
  const timedOut = transportError.name !== "AbortError" &&
    (transportError.code === "UND_ERR_CONNECT_TIMEOUT" || transportError.code === "UND_ERR_HEADERS_TIMEOUT");
  const expired = inferenceDeadlines.has(transportDeadline) && transportDeadline.aborted && transportDeadline.reason === error;
  return timedOut || expired ? new InferenceTransportTimeout(inferenceTimeoutMessage, { cause: error }) : error;
}

export function inferenceTransportHandoff(signal, options, error) {
  if (signal?.aborted !== false || options?.inferenceHandoff !== true) return null;
  const seen = new Set();
  while (error instanceof Error && error.name !== "AbortError" && !seen.has(error)) {
    if (error instanceof InferenceTransportTimeout)
      return new SDKError(inferenceHandoffCode, inferenceTimeoutMessage, "uncertain");
    seen.add(error);
    error = error.cause;
  }
  return null;
}

// Call when the selected inference reply ends before its first output was
// relayed. relayed counts the execution events already emitted; a published
// reply, a canceled call or a request without the host's grant grants nothing.
export function inferenceInterruptedHandoff(signal, options, relayed) {
  if (signal?.aborted !== false || options?.inferenceHandoff !== true || relayed !== 0) return null;
  return new SDKError(inferenceInterruptedHandoffCode, inferenceInterruptedMessage, "uncertain");
}

function validPermit(request, result) {
  const facts = request.facts;
  const counts = [result.totalRetries ?? 0, result.providerRetries ?? 0, result.attempt ?? 0];
  return namedStep(request.step) && result.step === request.step && result.action === "wait"
    && !["unsafe", "revoked", "canceled", "budget-exhausted", "auth-recovery-unavailable",
      "not-retryable", "attempt-limit", "invalid-random", "delay-limit", "short-wait-exceeded",
      "selected-scope-refused", "budget-unavailable", "policy-unavailable", "step-limit",
      "no-eligible-account"].includes(result.reason)
    && !["auth-refusal", "request-refusal", "content-refusal", "unknown"].includes(result.class)
    && result.scope !== "unknown" && !(result.class === "quota" && result.scope === "request")
    && facts?.complete === true
    && ["provider.execute", "tool.call", "module.call"].includes(facts.operation)
    && facts.phase === "response" && Number.isInteger(facts.status)
    && facts.status >= 200 && facts.status <= 599 && !(facts.status >= 300 && facts.status < 400)
    && ![201, 202, 206].includes(facts.status)
    && ["read-only", "rejected-before-effect"].includes(request.evidence)
    && counts.every(value => Number.isSafeInteger(value) && value >= 0) && counts[1] <= counts[0];
}

// The host classifies refusals even when evidence is empty. It owns all retry
// limits and waiting; this helper never sleeps or refreshes credentials.
export async function decideRequest(signal, host, request) {
  if (!signal || typeof signal.throwIfAborted !== "function" || typeof host?.hostCall !== "function") {
    throw new SDKError("invalid_params", "Request decision requires its host and signal");
  }
  signal.throwIfAborted();
  const authority = { step: request?.step, evidence: request?.evidence, facts: { ...request?.facts } };
  const result = await host.hostCall("request.recover", request);
  signal.throwIfAborted();
  if (!result || typeof result !== "object" || Array.isArray(result)
    || result.retry != null && typeof result.retry !== "boolean"
    || result.retry === true && !validPermit(authority, result)) {
    throw new SDKError("invalid", "Host returned an invalid request retry permit");
  }
  return { ...result };
}

// classify returns null for success, otherwise bounded facts and declarative
// rules. It must preserve the response body when a retry is denied.
export async function requestWithPolicy(signal, host, step, request, transport, classify) {
  if (!signal || !host || typeof host.hostCall !== "function" || !namedStep(step) || !(request instanceof Request)
    || typeof transport !== "function" || typeof classify !== "function") {
    throw new SDKError("invalid_params", "Request policy requires its named request, host, transport and classifier");
  }
  const original = request.clone();
  for (;;) {
    signal.throwIfAborted();
    // manual also prohibits fetch's implicit cross-origin/downgrade forwarding.
    const response = await transport(original.clone(), { signal, redirect: "manual" });
    try {
      signal.throwIfAborted();
      if (!(response instanceof Response) || response.redirected
        || response.type !== "opaqueredirect" && (response.status < 200 || response.status > 599)) {
        throw new SDKError("invalid", "Request transport returned an invalid or redirected response");
      }
      if (response.type === "opaqueredirect") {
        return { response, decision: null };
      }
      const failure = await classify(response);
      signal.throwIfAborted();
      if (response.bodyUsed || response.body?.locked) {
        throw new SDKError("invalid", "Request classifier did not preserve the response body");
      }
      if (response.status >= 300 && response.status < 400) return { response, decision: null };
      if (!failure || !failure.facts?.operation) return { response, decision: null };
      const facts = { ...failure.facts, status: response.status };
      const decision = await decideRequest(signal, host, {
        ...failure, step, facts, evidence: facts.complete === true ? failure.evidence || "" : "",
      });
      if (response.bodyUsed || response.body?.locked) {
        throw new SDKError("invalid", "Request classifier did not preserve the response body");
      }
      if (!decision.retry) return { response, decision };
      await response.body?.cancel();
    } catch (error) {
      try { await response?.body?.cancel(); } catch { /* Preserve the original failure. */ }
      throw error;
    }
  }
}

// Final response authority is explicit. A previous callback classification is
// never promoted to an execution result by this helper.
export function refusedExecution(failure, windows = []) {
  return {status: failure.facts.status, outcome: "not-started", refusal: {
    step: failure.step, facts: failure.facts, rules: failure.rules,
    evidence: failure.evidence, windows,
  }};
}

export function handoffExecution(step, code, message, retryAfterMs) {
  return refusedExecution({
    step, evidence: "rejected-before-effect", rules: [],
    facts: {
      status: 429, code, message, retryAfterMs, operation: "provider.execute",
      phase: "admission", complete: true,
    },
  });
}
