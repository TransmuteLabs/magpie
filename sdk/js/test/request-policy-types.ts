import { decideRequest, requestWithPolicy, refusedExecution, handoffExecution, inferenceTransportDeadline,
  markInferenceTransportTimeout, inferenceTransportHandoff, inferenceInterruptedHandoff, type SDKError, type Capability, type ExecuteOptions,
  type ExecuteRequest, type Stream, type RequestRecoveryRequest, type RequestRecoveryResult, type RequestPolicyHost } from "../index.js";
declare const stream: Stream;
declare const signal: AbortSignal;
declare const execute: ExecuteRequest;
const capabilities: Capability[] = ["request-inference-transport-handoff", "request-inference-handoff"];
const selected: ExecuteOptions = { method: "POST", path: "/messages", query: "", proxy: "", inferenceHandoff: true };
const legacy: ExecuteOptions = { ...selected, inferenceHandoff: false, freeInferenceHandoff: true };
const deadline: AbortSignal = inferenceTransportDeadline(1000);
const marked = markInferenceTransportTimeout(signal, undefined, new Error(), deadline);
const report: SDKError | null = inferenceTransportHandoff(signal, execute.options, marked);
void inferenceTransportHandoff(signal, selected, marked);
void inferenceTransportHandoff(signal, legacy, marked);
const interrupted: SDKError | null = inferenceInterruptedHandoff(signal, execute.options, 0);
void inferenceInterruptedHandoff(signal, selected, 0);
void inferenceInterruptedHandoff(signal, legacy, 0);
// @ts-expect-error The relayed frame count is a number.
void inferenceInterruptedHandoff(signal, selected, "0");
// @ts-expect-error Handoff options on the typed caller must be boolean.
const invalidGrant: ExecuteOptions = { ...selected, inferenceHandoff: "true" };
void [capabilities, report, interrupted, invalidGrant];
const refusal: RequestRecoveryRequest = {
  step:"asset",facts:{status:429,code:"pace",operation:"tool.call",phase:"response",complete:true},
  evidence:"",rules:[{id:"pace",status:[429],code:"pace",class:"transient-rate",scope:"account"}],
};
void decideRequest(signal,stream,refusal);
void requestWithPolicy(signal,stream,"asset",new Request("https://fixture.invalid/asset"),fetch,()=>refusal);

const finalRefusal = refusedExecution(refusal, [{id:"free", models:["free"], retryAfterMs:42000}]);
void finalRefusal.refusal?.windows?.[0].models;

const handoff = handoffExecution("local-queue", "queue-timeout", "capacity exhausted", 5000);
if (handoff.refusal) {
  // @ts-expect-error Admission handoff is only a final executor result.
  void decideRequest(signal, stream, handoff.refusal);
}

const permit: RequestRecoveryResult = {
  step: "asset", action: "wait", retry: true, reason: "retry", class: "transient-rate",
  scope: "account", rule: "pace", attempt: 0, totalRetries: 1, providerRetries: 1,
};
const host: RequestPolicyHost = { async hostCall(_method, request) {
  return { ...permit, step: request.step };
} };
void requestWithPolicy(signal, host, "asset", new Request("https://fixture.invalid/asset"), fetch,
  async response => { await response.clone().arrayBuffer(); return refusal; });
const invalidAction: RequestRecoveryResult = { ...permit,
  // @ts-expect-error The callback uses wait/next-account/terminal, never a module-owned retry action.
  action: "retry",
};
void invalidAction;
