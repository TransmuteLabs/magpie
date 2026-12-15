# Gateway middleware

A plugin can be a JS gateway plugin: JavaScript that magpie runs inside its gateway on the requests agents send and the replies they get back (middleware), on the order a pool's accounts or keys are tried in (`strategies`), and on each usage row (`onUsage`), whatever provider serves them. It is separate from the provider plugins in [Provider and plugin ownership](provider-plugins.md), which run on Bun in the plugin host. Middleware runs in the gateway's own process on [moejs](https://github.com/MoeForge/moejs), a JavaScript engine written in Go, because it sits on every request and every streamed event.

## Responsibilities and sources of truth

| Part | Responsibility | Source |
| --- | --- | --- |
| Discovery | Find a plugin's gateway module: `magpie.middleware` (or its alias `magpie.gateway`) in its package.json, or a path to a `*.middleware.js` / `*.gateway.js` (or `.mjs`) file | `plugin.Middleware` in [`internal/plugin/middleware.go`](../../internal/plugin/middleware.go) |
| Bun host | Skip a plugin that is middleware only (no `main`, no `exports`) | `Middleware(...)` check in [`host.go`](../../internal/plugin/host.go) |
| Load and run | Compile, pool runtimes, call hooks with limits, count calls and failures | [`internal/middleware`](../../internal/middleware): `middleware.go`, `run.go` |
| Gateway | Run the chain on agents' requests only, as one `gwmw.Agent` on the gateway's middleware point; the built-in plugin `middleware` registers it (`middleware.Chain`), and with that plugin off no middleware runs | `serveAgent` in [`internal/gateway/middleware.go`](../../internal/gateway/middleware.go), called from `gateway.go` and `codex_backend.go`; [`internal/gwmw`](../../internal/gwmw/gwmw.go), [`plugins/middleware`](../../plugins/middleware/middleware.go); [Plugin runtime](plugin-runtime.md) |
| Routings and usage | A module's `strategies` are routings `<short name>/<name>` (`routes.Register`) and its `onUsage` gets allow-listed usage rows, both while the gateway serves `middleware.Points()` (a `usage.Observer` the `middleware` plugin registers) | [`points.go`](../../internal/middleware/points.go) |
| GUI and CLI | Show each middleware's hooks, calls, µs per call, failures and load error; its routings and how often they were asked; its usage rows and those dropped. The routings served are `jsRoutings` in the state, the Routing page's groups and the Plugins page's list, offered in every routing picker; `magpie group set <id> routing=<plugin>/<name>` takes one | `middleware.States()`; `pluginEntryJSON.Middleware` in [`internal/gui/plugins.go`](../../internal/gui/plugins.go), `mwLine` in `plugins.js`, `listPlugins` in [`plugins_cli.go`](../../internal/cli/plugins_cli.go) |
| Options | A middleware's `options` in plugins.json, as `ctx.options`; changing only the options of an `InMagpieOnly` plugin leaves the Bun host and its provider cache running, since the middleware reads those options again itself; options of a plugin with a Bun entry still restart its host; set by name, spec, short name or the name without its scope (`plugin.Called`: agent-aider, which was its short name before `agent-`, `tools-` and `page-` came off too); a package's `magpie.options` is only the editor's example | `SetOptions`, `ShortName` in [`store.go`](../../internal/plugin/store.go); `pluginOptions` in `plugins_cli.go`; `optionsEditor` in `plugins.js` |
| Kind | Whether a plugin is a provider, middleware or both, shown on every card and row, also for one that is off | `isMiddleware`, `middlewareOnly` in `pluginEntryJSON`; `kind: "middleware"` market entries (`market.json`, the community `registry.json`); `kindChip` in `plugins.js` |
| Community middleware | Ready-made packages (`@magpie-community/middleware-<name>`), mostly New API's channel settings | `packages/{param-override,model-map,system-prompt,word-guard,think-tags,antigravity-cloak}` in [magpie-community/plugins](https://github.com/magpie-community/plugins), tested with `scripts/middleware.mjs` |
| User docs | The hooks, `ctx` and an example for plugin authors | [usemagpie.ai/docs/plugins#middleware](https://usemagpie.ai/docs/plugins#middleware) (`site/public/docs/*plugins.html`) |

plugins.json is the source of truth for which middleware is installed and on, in its order; a middleware that is off isn't loaded.

## Installable SDK middleware (API 1.8)

An installed SDK primary may opt into `gateway-middleware` and declare a
`middleware` descriptor with request, account, provider, event and response
flags. This is separate from asynchronous `gateway-hooks`, ledger observation
and routing strategies. Private services inherit none of this authority.
The Go contract is [`pkg/extension/middleware.go`](../../pkg/extension/middleware.go);
the JS SDK implements the same descriptor and bounded unary methods.

[`extensionMiddlewareAgent`](../../internal/gateway/extension_middleware.go)
joins the ordinary `serveAgent` chain after legacy middleware. It selects
installed modules from the serving gateway's manager and uses the same
account skip, per-provider try and response parser points described below.
Each request keeps its own state and selected package/config lease;
each provider try starts from the accepted request body. Key tries clear
the previous account context. The account DTO contains a per-module opaque
reference and sanitized provider/kind/model metadata, without account
identity, credentials, request headers or vendor endpoints.

Origins default to `local` and `magpie-key`; other origins require explicit
registration. Unknown origins and disabled modules stay cold. All five
hooks have read-only host authority, cannot emit events or acceptance and
cannot borrow an account or session scope. Only the request hook may reject,
only the account hook may skip and only the event hook may drop an event.
Request and provider transforms cannot change the caller-authorized model,
stream setting or client tool declarations/choice.

[`MiddlewareRun`](../../internal/extension/middleware.go) rechecks the selected
package revision, configuration and enablement after it obtains a worker slot
and again after validating the result. Host callbacks recheck the same selection.
These checks release catalog and state locks before the worker or upstream
handles the request. Disabling and re-enabling a module revokes previous
selections. Cancellation closes the request lease. Startup
has a one-second budget; hooks have 250 ms, or 50 ms per event. Hook failure
retains the last accepted body/state. DTO bodies are limited to 1 MiB and
request state to 64 KiB. Oversized or compressed replies pass through
unchanged; response buffering stays bounded. These limits apply to the SDK
wrapper; the legacy JS wrapper retains its existing behavior.

SDK synthetic verification uses `TestMiddlewareExplicitRootContract`,
`TestMiddlewareDTOAuthorityAndBounds`, `TestSDKMiddleware*` and
`TestSDKResponseHooks*`. This establishes the ordinary local owner contract,
not live community-package or vendor compatibility.

## Runtime path

1. `serveAgent` establishes the [gateway session identity and optional recording](gateway-sessions.md), runs the [asynchronous request hooks](gateway-request-hooks.md), then calls `Begin` on each registered `gwmw.Agent` with the request's protocol, model, stream flag, path, agent and caller. The legacy JS chain starts at `middleware.Begin`. With no middleware it calls `serve` directly.
   `ctx.agent` is `agentOf(r)`, the client that sent this request. Legacy middleware and asynchronous hooks receive `ctx.caller`, the linked SDK caller shape `{agent, name, via}`. [`pluginCaller`](../../internal/gateway/plugin_caller.go) supplies the same recorded origin as the provider fetch's `x-magpie-caller-*` headers. `via` lists the computers that passed on the request, starting at the agent's machine. A local agent has `via: []`. An unknown client is `other`, unless the gateway key the user made for it, the app's own X-Title or HTTP-Referer, the Electron app its User-Agent names, its web page's site, its browser extension's id or, on this computer, the installed app holding its connection names it: `unnamedClient` in [`client_unnamed.go`](../../internal/gateway/client_unnamed.go). Legacy middleware can reject an agent in `onRequest` before provider selection, including when another magpie forwarded the request (`TestMiddlewareToldTheCaller`).
2. `Run.Request` passes the agent's body, in its own API, to each `onRequest` in turn. An object returned is the body the next middleware and the gateway get; `undefined` keeps the bytes as they were. `ctx.reject(status, message)` stops the chain, and the agent gets that error in its API's shape (`writeError`).
3. `Run.Tried` runs each `onProvider` on the body each time `serve` tries it on a provider, just before that try is sent (`triedOn` in the candidate loop of `gateway.go`; `serveAgent` puts the runs that are `gwmw.Tried` on the request's context). `ctx.provider` says which: `id`, `name`, `account` (the subscription's kind, as `accountAgent` gives it: `claude`, `antigravity`, …; absent for a key), `model`, the model's id there, and `origin`, the `scheme://host[:port]` the provider is sent to (`provider.UpstreamOrigin`, #8519), so a plugin can act on one vendor however many provider ids point at it. It has no userinfo, path, query or fragment, where a URL can hold a secret. It is absent for a plugin's provider, whose transport is its own, and for a provider whose protocols go to different hosts, since the try's protocol isn't chosen yet when `onProvider` runs (`TestMiddlewareProviderOrigin`, `TestUpstreamOrigin`). Every try starts again from the body `onRequest` left, so what one provider is sent changes no other try's: this is how a plugin acts on one vendor only, for an agent such as Claude Desktop whose model names say nothing of where they go. `null` and `ctx.reject` turn nothing away here; the request has been routed.
4. `Run.Account` runs each `onAccount(account, ctx)` before each try on a subscription account, at the top of the candidate loop in `gateway.go` (`accountSkipped`; `serveAgent` puts the runs that are `gwmw.Accounts` on the request's context beside the `gwmw.Tried` ones), before anything of the try is done: no Codex reset is spent (`resetBeforeCredits`), no body is built and nothing is sent. `account` is `{ref, provider, name, kind, model}`; `ref` is an HMAC-SHA256 (first 16 bytes, hex) of the middleware's name (`plugin.Name`: a package's name without its version, a file's path) and the account's agent, user and plan, lower-cased, keyed by a random key made once per install in `account-ref.key` in magpie's config folder (`accountRef`, `refKey` in [`account.go`](../../internal/middleware/account.go)). So it is the same on every request and after a restart, different for each middleware, and the email can't be found from it without that key, even by someone who knows the email to try. The plan is part of who the account is, so a plan change gives a new ref. A key file that can't be read is never written over: that process makes refs with a key of its own and logs it. `{skip: true}` passes the account over for this request: the next candidate is asked, as past an account that can't be used, with a `passed over by middleware <name>` line in the call's fallback, and the account isn't rested, held or counted against. When the last candidate is passed over, nothing is sent (no fail-open): the agent gets the failure of a candidate asked before it, or, with none, the 404 "none of <model>'s models is ready" a request with no member ready gets. The first `{skip: true}` wins, and the middleware after it isn't asked. A try on a key asks no `onAccount`. `ctx.account` is set to the same object for that middleware's later hooks of the try (`onProvider`, `onEvent`, `onResponse`), and taken away on a key's try.
5. `Run.Wrap` wraps the response writer when some middleware has `onEvent` or `onResponse`. An SSE reply is split into events. Each event whose data is a JSON object goes to every `onEvent` that wants its name (`export const events`): an object replaces it, `null` drops it, and `undefined` writes the original bytes. `data: [DONE]` and other non-object data pass by. A whole JSON reply is buffered for `onResponse`, with `ctx.status` set. A reply with a `Content-Encoding` passes as-is.
6. `Run.End` returns the runtimes to their pools.

Each middleware gets one runtime for the whole request, so its hooks share `ctx.state`. Runtimes come from a per-middleware `sync.Pool` and modules are compiled once per load. Compiling a plugin's module (imports kept inside the plugin) is [`internal/jsmod`](../../internal/jsmod/jsmod.go), which agent plugins ([Agent wiring](agent-wiring.md)) share.

Only requests agents send go through `serveAgent`. magpie's own requests (thread titles, the router's classifier, the search and vision stand-ins) call `serve` directly. A search or an image's description asked while an agent's request is served is made on that request's context, and takes the request's middleware off it (`ownAsk`): the runtimes are the request's, which one goroutine may use at a time (moejs), and `Run` has no lock to hold callers to it, and these asks go beside it and each other, so images described at once ran `onProvider` on one runtime and the gateway died of `concurrent map read and map write`. Nor does the hooks' `ctx` describe them: a description's body is Chat and a search's Anthropic, whatever `ctx.protocol` names, and `ctx.model` and `ctx.stream` are the agent's (#3695, `TestImagesDescribedWithoutTheAgentsMiddleware`, `TestSearchesWithoutTheAgentsMiddleware`). Middleware sees bodies before redaction, which still applies upstream, through the `redact` plugin's masker; masking asked for with no masker serving sends nothing ([Plugin runtime](plugin-runtime.md)).

## Routings and usage rows

`Points()` is the gateway's observer for both. `plugins/middleware` declares
it as the observer factory in its linked SDK feature. The feature runtime
registers it with `usage.Observe` and only the gateway process serves it.
While serving, the observer refreshes the catalog on list reads and local
writes, with a background check for writes from other processes. It registers
each strategy as `<short name>/<name>` using the package's short name or the
file's base name without `.middleware`/`.gateway` and its extension. A reload
or the module going off removes those registrations. A strategy with no
serving plugin falls back to listed order (`routingOf`). During a restart,
the current observer keeps its registrations when an earlier stop finishes.

- A strategy is `strategies[name]`, a function `(pool, seats, options)` or an object with `order`. `seats` are `routes.Seat` in camelCase JSON (`key`, `account`, `known`, `learns`, `used`, `soon` in unix ms, `pace`, `weight`, `resting`, `tokens`). It returns an order of the seat indexes.
- Each module has one runtime for its strategies and `onUsage`, so they share module state; one call runs at a time.
- `onUsage(row, options)` gets a row of the allow-list in `usageRow`: time, operation, agent, provider and its account and key, the caller's key, model, requested, served, tokens, ms, ttftMs, status, errType, kind, rejected, tries and cost. No bodies, prompts, errors' text, sessions or request ids. Rows are queued (1024) and taken by one worker, off the request path; a full queue drops the row and counts it.
- A routing of this form (`provider.PluginRouting`: a name of `A-Za-z0-9._-`, a slash, a name) is kept in providers.json as saved, by a provider's and a group's Save alike, whether or not a plugin serves it now, so turning a plugin off and on again keeps the groups routed by it. A file's base name is made into such a name (other characters become `-`). `magpie group set <id> routing=<plugin>/<name>` takes the same form.

## Constraints and failure behavior

- Limits: 15s for `onRequest`, each `onAccount` and each `onProvider`, 5s for `onResponse`, 1s for each `onEvent`, 15s to load. A hook past its limit is interrupted, and that middleware sits out the rest of the request (`Run.out`): its later hooks aren't called, so a stuck one costs a request one limit, not one per try or event. The limits are wall-clock and far past what a hook takes, because on a busy machine a hook also waits for a CPU, and one cut short sends the body as the agent wrote it: a middleware that rewrites the prompt then misses the vendor's prompt cache for that turn. On Windows with 64 busy processes on 32 threads, history-trim on a 6 MB body took up to 1.4s (idle: 111ms), and failed 3 of 30 at the old 250ms. The hooks that decide what is sent and to whom have the most room, because a request would rather wait than miss the cache: `onRequest` and `onProvider` shape the body that goes upstream, and an `onAccount` cut short uses an account it might have passed over and leaves its middleware's `onProvider` out of the request. A load has as long, because a runtime is loaded on the request's path whenever the middleware's pool has none ready (concurrent requests, or a GC that emptied it), and a load that runs out has its middleware sit out the request the same way, rather than loading again for each later hook and event. `onResponse` and `onEvent` change only what the agent gets back, never the prefix the vendor cached, and hold the reply while they run. ZoeCats asked for this room after 5s (`TestPromptAndAccountHooksHaveRoom`, `TestOutOfTimeLoadSitsOutTheRequest`). The timer's func is waited for in `disarm`, so an interrupt never lands on the runtime's next call (#3742).
- Fail open: a hook that throws, returns something that is neither an object, `null` nor `undefined` (an `onProvider` returning `null` too), or is interrupted leaves the request or event as it was. An `onAccount` that fails, or returns `null`, uses the account; only `{skip: true}` passes it over. The failure is counted and kept as the last error, and logged at most 60 lines a minute.
- A middleware imports only relative files; packages must be bundled into it.
- Reload: a change to plugins.json or to a middleware file is picked up by the next request at most a second later (`stamp`).
- A strategy has 5s, waiting for its runtime included (a trivial one was held up to 762ms on that busy Windows machine, and 5 of 8000 ran out at the old 20ms, each a different account than the strategy chose, so it has room well past that; a stuck one costs each request 5s); one that throws, runs out of time or returns what isn't an order of the seats leaves them in their listed order (fail open), counted and logged as a failure. `onUsage` has 1s and fails open the same way. A request never waits for `onUsage`.
- Stats count the whole call, including parsing JSON into the runtime and writing it back. Calls are counted in the process that runs the gateway, so `magpie plugin` shows hooks and load errors only.
- Large integers: JavaScript represents every JSON number as an IEEE-754 float64 (`Number.MAX_SAFE_INTEGER` = ±9007199254740991), which would round unmodified Snowflake IDs and 64-bit keys in tool arguments when a middleware returns a parsed body (ZeroX2017 on X: `9007199254740993` rounded to `9007199254740992`). `Run.apply` calls `scanUnsafeInts` / `restoreUnsafeInts` ([`bigint.go`](../../internal/middleware/bigint.go)) to preserve unmodified raw integer literals beyond ±9007199254740991 across `ParseJSON` / `AppendJSON` (including array shifts), with a zero-allocation `hasLongDigits` fast path skipping payloads that contain no 16-digit run (`TestMiddlewarePreservesUnsafeIntegers`, `TestMiddlewareUnsafeIntRespectsEdits`).

Measured with a real account and real Claude Code: about 1–1.6µs an event, 0.2–0.7ms an `onRequest` that parses and rewrites Claude Code's ~80KB body. `BenchmarkEvent` is about 0.9µs, 11 allocations.

## Verification

```sh
go test -tags nogui ./internal/middleware   # TestStrategy*, TestOnUsage*, TestDocsExample: points.go
go test -tags nogui -run 'TestParseRouting|TestPluginListSaysMiddleware' ./internal/cli
go test -tags nogui -run TestPluginRoutingKept ./internal/provider
go test -tags nogui -run TestOnServesStrategies ./plugins/middleware
node --test internal/gui/tests/routing-js.test.cjs
go test -tags nogui -run 'TestMiddlewareThroughGateway|TestMiddlewareToldTheCaller|TestMiddlewareOnProviderPerTry|WithoutTheAgentsMiddleware|TestOnAccountSkip' ./internal/gateway
go test -tags nogui -run 'TestOnAccount|TestAccountRefKey' ./internal/middleware
go test -tags nogui -run TestPluginListSaysMiddleware .
go test -tags nogui -run "TestSetOptionsShortName|TestBuiltinMarket" ./internal/plugin
go test -tags nogui -bench Event ./internal/middleware
node --test internal/gui/tests/plugin-middleware.test.cjs
# in magpie-community/plugins: each package runs its cases.json through the hooks
bun test packages/think-tags packages/model-map packages/param-override packages/system-prompt packages/word-guard packages/antigravity-cloak
```
