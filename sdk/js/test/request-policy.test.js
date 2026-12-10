import assert from "node:assert/strict";
import { test } from "node:test";
import { requestWithPolicy, decideRequest, refusedExecution, handoffExecution, validateManifest,
  inferenceTransportDeadline, inferenceTransportHandoff, markInferenceTransportTimeout } from "../index.js";
import * as sdk from "../index.js";
import { harness, manifest, moduleFor } from "./helpers.js";

function inferenceManifest(capability = "request-inference-transport-handoff") {
  const descriptor = manifest(["outbound-executor", "request-policy", capability]);
  descriptor.contract.version.minor = 12;
  descriptor.providers = [{ id: "vendor", name: "Vendor", protocols: ["chat"] }];
  return descriptor;
}

test("inference transport handoff negotiates independently of the legacy paired capability", () => {
  const descriptor = inferenceManifest();
  assert.deepEqual(validateManifest(descriptor).contract, descriptor.contract);
  for (const capability of ["request-policy", "outbound-executor"]) {
    const incomplete = structuredClone(descriptor);
    incomplete.contract.capabilities = incomplete.contract.capabilities.filter(value => value !== capability);
    assert.throws(() => validateManifest(incomplete), /Inference transport handoff requires/);
  }
  descriptor.contract.version.minor = 11;
  assert.throws(() => validateManifest(descriptor), /Request policy requires SDK API 1.12/);
  const legacy = inferenceManifest("request-inference-handoff");
  assert.throws(() => validateManifest(legacy), /Native inference handoff requires/);
  legacy.contract.capabilities.push("inbound-codec");
  legacy.inbounds = [{ id: "native", path: "/fixture/native" }];
  assert.deepEqual(validateManifest(legacy).contract, legacy.contract);
});

test("inference transport handoff requires a live grant and a marked pre-header timeout", () => {
  const controller = new AbortController(), { signal } = controller;
  const grant = { inferenceHandoff: true };
  const timeout = Object.assign(new Error("private upstream address"), { code: "UND_ERR_HEADERS_TIMEOUT" });
  const connect = Object.assign(new Error("private connection details"), { code: "UND_ERR_CONNECT_TIMEOUT" });
  for (const cause of [timeout, new TypeError("fetch failed", { cause: connect })]) {
    const marked = markInferenceTransportTimeout(signal, undefined, cause);
    assert.equal(marked.cause, cause);
    assert.equal(inferenceTransportHandoff(signal, grant, cause), null);
    const report = inferenceTransportHandoff(signal, grant, new Error("adapter", { cause: marked }));
    assert.equal(report.code, "inference_unpublished_timeout");
    assert.equal(report.outcome, "uncertain");
    assert.equal(report.message, "inference transport timed out before response headers");
    for (const options of [undefined, {}, { freeInferenceHandoff: true }, { inferenceHandoff: false }, { inferenceHandoff: "true" }])
      assert.equal(inferenceTransportHandoff(signal, options, marked), null);
  }
  const cycle = new Error("cycle");
  cycle.cause = cycle;
  for (const cause of [null, "timeout", { code: timeout.code }, new DOMException("aborted", "AbortError"),
    new DOMException("expired", "TimeoutError"), new TypeError("fetch failed"), cycle, new Error("adapter", { cause: timeout }),
    ...["ECONNRESET", "ENOTFOUND", "ETIMEDOUT", "UND_ERR_BODY_TIMEOUT"].map(code => Object.assign(new Error(), { code }))]) {
    assert.equal(markInferenceTransportTimeout(signal, null, cause), cause);
    assert.equal(inferenceTransportHandoff(signal, grant, cause), null);
  }
  assert.equal(markInferenceTransportTimeout(signal, new Response(), timeout), timeout);
  const marked = markInferenceTransportTimeout(signal, null, timeout);
  controller.abort();
  assert.equal(markInferenceTransportTimeout(signal, null, timeout), timeout);
  assert.equal(inferenceTransportHandoff(signal, grant, marked), null);
});

test("inference transport handoff verifies the exact expiry of the selected transport deadline", async () => {
  const parent = new AbortController(), deadline = inferenceTransportDeadline(0);
  const lookalike = AbortSignal.abort(new DOMException("expired", "TimeoutError"));
  const mark = (error, timer) => markInferenceTransportTimeout(parent.signal, null, error, timer);
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.equal(deadline.aborted, true);
  assert.equal(mark(lookalike.reason, lookalike), lookalike.reason);
  assert.equal(mark(lookalike.reason, deadline), lookalike.reason);
  assert.equal(mark(deadline.reason), deadline.reason);
  const marked = mark(deadline.reason, deadline);
  assert.equal(marked.cause, deadline.reason);
  assert.equal(inferenceTransportHandoff(parent.signal, { inferenceHandoff: true }, marked)?.outcome, "uncertain");
  parent.abort();
  assert.equal(mark(deadline.reason, deadline), deadline.reason);
});

test("inference interrupted handoff requires a live grant and no relayed output", () => {
  const { inferenceInterruptedHandoff } = sdk;
  assert.equal(typeof inferenceInterruptedHandoff, "function");
  const controller = new AbortController(), { signal } = controller;
  const grant = { inferenceHandoff: true };
  const report = inferenceInterruptedHandoff(signal, grant, 0);
  assert.equal(report.code, "inference_unpublished_interrupted");
  assert.equal(report.outcome, "uncertain");
  assert.equal(report.message, "inference reply ended before any output was relayed");
  for (const options of [undefined, {}, { freeInferenceHandoff: true }, { inferenceHandoff: false }, { inferenceHandoff: "true" }])
    assert.equal(inferenceInterruptedHandoff(signal, options, 0), null);
  for (const relayed of [1, -1, "0", 0.5, null, undefined, NaN])
    assert.equal(inferenceInterruptedHandoff(signal, grant, relayed), null);
  assert.equal(inferenceInterruptedHandoff(undefined, grant, 0), null);
  controller.abort();
  assert.equal(inferenceInterruptedHandoff(signal, grant, 0), null);
});

test("inference interrupted handoff returns one uncertain worker result and fences attempted output", async () => {
  const { inferenceInterruptedHandoff } = sdk;
  assert.equal(typeof inferenceInterruptedHandoff, "function");
  let attempts = 0;
  const ended = new Error("private reply ended");
  const worker = harness({ manifest: inferenceManifest(), handlers: {
    async "provider.execute"(ctx, call, stream) {
      attempts++;
      let relayed = 0;
      if (call.id === "pending") void stream.emit("flush");
      if (call.id === "relayed") {
        await stream.emit("accepted", { operationId: call.scope.operation });
        relayed = 1;
      }
      throw inferenceInterruptedHandoff(ctx.signal, call.params.options, relayed) ?? ended;
    },
  } });
  try {
    worker.send({ kind: "call", id: "configure", method: "component.configure",
      params: { component: "primary", instance: "instance", contract: {}, config: { version: "1", values: {} } } });
    assert.equal((await worker.received.next()).error, undefined);
    for (const id of ["unpublished", "relayed", "pending", "legacy-only"]) {
      worker.send({ kind: "call", id, method: "provider.execute", scope: { plugin: "fixture", provider: "vendor", operation: id },
        params: { model: "chosen", protocol: "chat", options: id === "legacy-only" ? { freeInferenceHandoff: true } : { inferenceHandoff: true } } });
      let reply = await worker.received.next();
      if (id === "relayed" || id === "pending") {
        assert.equal(reply.event, id === "relayed" ? "accepted" : "flush");
        if (id === "relayed") worker.send({ kind: "ack", id, seq: reply.seq });
        reply = await worker.received.next();
      }
      assert.equal(reply.kind, "result");
      assert.equal(reply.id, id);
      if (id === "unpublished") assert.deepEqual(reply.error, {
        code: "inference_unpublished_interrupted", message: "inference reply ended before any output was relayed", outcome: "uncertain",
      });
      else if (id === "relayed" || id === "legacy-only") assert.equal(reply.error.code, "internal");
      else {
        assert.equal(reply.error.code, "uncertain");
        assert.equal(reply.error.outcome, "uncertain");
      }
    }
    assert.equal(attempts, 4);
  } finally { await worker.close(); }
});

test("inference transport handoff returns one uncertain worker result and fences attempted output", async () => {
  let attempts = 0;
  const timeout = Object.assign(new Error("private transport cause"), { code: "UND_ERR_HEADERS_TIMEOUT" });
  const worker = harness({ manifest: inferenceManifest(), handlers: {
    async "provider.execute"(ctx, call, stream) {
      attempts++;
      if (call.id === "accepted") await stream.emit("accepted", { operationId: call.scope.operation });
      if (call.id === "pending") void stream.emit("flush");
      const marked = markInferenceTransportTimeout(ctx.signal, undefined, timeout);
      throw inferenceTransportHandoff(ctx.signal, call.params.options, marked) ?? timeout;
    },
  } });
  try {
    worker.send({ kind: "call", id: "configure", method: "component.configure",
      params: { component: "primary", instance: "instance", contract: {}, config: { version: "1", values: {} } } });
    assert.equal((await worker.received.next()).error, undefined);
    for (const id of ["unpublished", "accepted", "pending", "legacy-only"]) {
      worker.send({ kind: "call", id, method: "provider.execute", scope: { plugin: "fixture", provider: "vendor", operation: id },
        params: { model: "chosen", protocol: "chat", options: id === "legacy-only" ? { freeInferenceHandoff: true } : { inferenceHandoff: true } } });
      let reply = await worker.received.next();
      if (id === "accepted" || id === "pending") {
        assert.equal(reply.event, id === "accepted" ? "accepted" : "flush");
        if (id === "accepted") worker.send({ kind: "ack", id, seq: reply.seq });
        reply = await worker.received.next();
      }
      assert.equal(reply.kind, "result");
      assert.equal(reply.id, id);
      if (id === "unpublished") assert.deepEqual(reply.error, {
        code: "inference_unpublished_timeout", message: "inference transport timed out before response headers", outcome: "uncertain",
      });
      else if (id === "legacy-only") assert.equal(reply.error.code, "internal");
      else {
        assert.equal(reply.error.code, "uncertain");
        assert.equal(reply.error.outcome, "uncertain");
      }
    }
    assert.equal(attempts, 4);
  } finally { await worker.close(); }
});

test("negotiated worker callback retains immutable scope and never sends account auth",async()=>{
  const module=moduleFor(async(ctx,_call,stream)=>decideRequest(ctx.signal,stream,{step:"read",facts:{status:401,operation:"tool.call",phase:"response",complete:true},rules:[],evidence:""}));
  module.manifest.contract.version.minor=12;
  module.manifest.contract.capabilities.push("request-policy");
  const worker=harness(module);
  const scope={plugin:"fixture",provider:"selected",account:"account",generation:3,operation:"original",attempt:1};
  try{
    worker.send({kind:"call",id:"configure",method:"component.configure",params:{component:"primary",instance:"instance",contract:{},config:{version:"1",values:{}}}});
    assert.equal((await worker.received.next()).error,undefined);
    worker.send({kind:"call",id:"parent",method:"operation.status",scope,auth:{token:"synthetic-private"}});
    const callback=await worker.received.next();
    assert.equal(callback.kind,"host.call");assert.equal(callback.method,"request.recover");
    assert.deepEqual(callback.scope,scope);assert.equal(callback.auth,undefined);
    assert.equal(JSON.stringify(callback).includes("synthetic-private"),false);
    const decision={retry:false,reason:"unsafe",class:"request-refusal",scope:"request",rule:"invalid",attempt:0};
    worker.send({kind:"host.result",id:callback.id,parent:callback.parent,result:decision});
    assert.deepEqual((await worker.received.next()).result,decision);
  }finally{await worker.close();}
});

test("request policy repeats only the same request after host permission", async () => {
  const signal = new AbortController().signal;
  const request = new Request("https://fixture.invalid/generate", {method:"POST",body:"same business bytes"});
  let sends = 0;
  let decisions = 0;
  const host = { async hostCall(method, facts) {
    assert.equal(method,"request.recover");
    assert.equal(facts.facts.status,429);
    assert.equal(facts.step,"generate");
    decisions++;
    return {step:"generate",action:decisions===1?"wait":"terminal",retry:decisions===1,class:"quota",scope:"account",rule:"quota",reason:"test",attempt:decisions-1};
  }};
  const result = await requestWithPolicy(signal,host,"generate",request,async (sent,options) => {
    sends++;
    assert.equal(options.redirect,"manual");
    assert.equal(sent.url,request.url);
    assert.equal(sent.method,"POST");
    assert.equal(await sent.text(),"same business bytes");
    return new Response("refused",{status:429});
  },() => ({facts:{operation:"provider.execute",phase:"response",complete:true},evidence:"rejected-before-effect",rules:[]}));
  assert.equal(sends,2);
  assert.equal(decisions,2);
  assert.equal(result.decision.class,"quota");
  assert.equal(await result.response.text(),"refused");
});

test("classification without evidence still calls the host; transport failure never does", async () => {
  const signal = new AbortController().signal;
  let decisions = 0;
  const host = {async hostCall(_method,facts) {
    decisions++;
    assert.equal(facts.evidence,"");
    return {retry:false,class:"request-refusal",scope:"request",rule:"request",reason:"unsafe",attempt:0};
  }};
  const request = new Request("https://fixture.invalid/search");
  const classify = () => ({facts:{operation:"module.call",phase:"response",complete:true},evidence:"",rules:[]});
  const result = await requestWithPolicy(signal,host,"search",request,async()=>new Response("bad request",{status:401}),classify);
  assert.equal(result.decision.class,"request-refusal");
  const disconnected = new Error("connection lost");
  await assert.rejects(requestWithPolicy(signal,host,"search",request,async()=>{throw disconnected;},classify), error=>error===disconnected);
  assert.equal(decisions,1);
});

test("canceled request cannot ask for permission",async()=>{
  const controller=new AbortController();controller.abort();
  await assert.rejects(decideRequest(controller.signal,{hostCall(){assert.fail("host called");}},{}));
});

test("final refusal preserves fresh typed timing and window applicability on the wire", async () => {
  const failure = {step:"inference",facts:{status:200,code:"budget",message:"window exhausted",operation:"provider.execute",phase:"response",complete:true,retryAfterMs:42000,resetAt:"2026-11-15T12:00:42Z"},rules:[{id:"budget",code:"budget",class:"quota",scope:"model"}],evidence:"rejected-before-effect"};
  const windows = [{id:"free-window",models:["free"],resetAt:"2026-11-15T12:00:42Z"}];
  const module = moduleFor(async()=>refusedExecution(failure,windows));
  module.manifest.contract.version.minor=12;
  module.manifest.contract.capabilities.push("request-policy");
  const worker=harness(module);
  try {
    worker.send({kind:"call",id:"configure",method:"component.configure",params:{component:"primary",instance:"instance",contract:{},config:{version:"1",values:{}}}});
    assert.equal((await worker.received.next()).error,undefined);
    worker.send({kind:"call",id:"final",method:"operation.status",scope:{plugin:"fixture"}});
    const reply=await worker.received.next();
    assert.equal(reply.error,undefined);
    assert.equal(reply.result.status,200);
    assert.equal(reply.result.outcome,"not-started");
    assert.deepEqual(reply.result.refusal,{...failure,windows});
  } finally {await worker.close();}
});

test("local admission handoff declares the executor and keeps its response hint", () => {
  const descriptor = manifest(["outbound-executor", "request-policy", "request-handoff"]);
  descriptor.contract.version.minor = 12;
  descriptor.providers = [{ id:"vendor", name:"Vendor", protocols:["chat"] }];
  assert.deepEqual(validateManifest(descriptor).contract, descriptor.contract);
  for (const capability of ["request-policy", "outbound-executor"]) {
    const incomplete = structuredClone(descriptor);
    incomplete.contract.capabilities = incomplete.contract.capabilities.filter(value => value !== capability);
    assert.throws(() => validateManifest(incomplete), /Request handoff requires/);
  }
  const result = handoffExecution("local-queue", "queue-timeout", "capacity exhausted", 5000);
  assert.deepEqual(JSON.parse(JSON.stringify(result)), {
    status:429, outcome:"not-started",
    refusal:{
      step:"local-queue", evidence:"rejected-before-effect", rules:[], windows:[],
      facts:{status:429, code:"queue-timeout", message:"capacity exhausted", retryAfterMs:5000,
        operation:"provider.execute", phase:"admission", complete:true},
    },
  });
});

test("final retry settings only bind manifests that opt in with both limits", () => {
  const descriptor = manifest(["outbound-executor", "request-policy", "final-retry-settings"]);
  descriptor.contract.version.minor = 16;
  descriptor.providers = [{ id:"vendor", name:"Vendor", protocols:["chat"] }];
  descriptor.settings = [
    { name:"maxSameAccountRetries", title:"Retries", kind:"integer", default:-1, minimum:-1, maximum:64 },
    { name:"maxRetryWaitMs", title:"Wait", kind:"integer", default:-1, minimum:-1, maximum:300000 },
  ];
  assert.deepEqual(validateManifest(descriptor).settings, descriptor.settings);
  const incomplete = structuredClone(descriptor);
  incomplete.settings.pop();
  assert.throws(() => validateManifest(incomplete), /Invalid or missing final retry setting/);
  const withoutPolicy = structuredClone(descriptor);
  withoutPolicy.contract.capabilities.splice(1, 1);
  assert.throws(() => validateManifest(withoutPolicy), /Final retry settings require request policy/);
  incomplete.contract.capabilities.pop();
  assert.deepEqual(validateManifest(incomplete).settings, incomplete.settings);
});
