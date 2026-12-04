package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/yetone/magpie/internal/catalog"
)

// Zen's free models on an OpenCode Go provider (CorrectRoad on X: "magpie
// 里面的 opencode go 为什么用不了 … 免费 hy4 和 deepseek 4.1 flash free").
// OpenCode itself shows Zen's free models (hy4-flash-free,
// deepseek-v4.1-flash-free, big-pickle …) to everyone, signed out, beside
// a Go subscription's models, so a Go user reads them as Go's. Go doesn't
// serve them: its own list has none of them, models.dev lists them under
// opencode (Zen), not opencode-go, and Go answers one 400 "Model is
// unavailable" or "Model hy4-flash-free isn't included in OpenCode Go"
// (plugins#1818). An OpenCode Go provider in magpie listed Go's models
// alone, so they couldn't be picked; one typed by hand went to Go first,
// and only its refusal sent it to Zen's free tier (RetryOpenCodeFreeOnZen).
//
// So an OpenCode Go key provider lists Zen's free models too, as models.dev
// has them at opencode (none it marks deprecated, none that gives no
// text), and asks them straight at Zen's free tier, as OpenCode asks
// them: at OpenCode 2's paths, dressed as OpenCode (gateway/zenfree.go),
// signed with the user's own key. Go's own free models
// (iceman-contributor-free) are Go's, asked on Go with the key.
//
// Which credential goes is OpenCode's rule (packages/core/src/plugin/
// provider/opencode.ts in 2.4.4): Zen is asked with "public" only when
// OpenCode holds no credential of the user's for it, no OPENCODE_API_KEY
// (models.dev's env for opencode and opencode-go alike), no OpenCode
// account signed in and no key saved for it. Captured from the 2.4.4
// binary on 2026-12-04 (testdata/opencode-2.4.4-credentials.json):
// signed out it sent deepseek-v4.1-flash-free "Bearer public"; with the
// key in OPENCODE_API_KEY, saved for OpenCode, or an account signed in,
// "Bearer <that key or token>", every other header the same. Free use
// signed out is counted per network (packages/app/src/session/composer/
// free-limit-panel.tsx), and past it Zen answers 429 FreeUsageLimitError,
// "subscribe to OpenCode Go to keep going": a Go subscriber's OpenCode,
// signed in, is asked with the subscriber's credential and goes on. magpie
// sent "public" in place of the user's Go key, so it was refused on a
// network where the user's own OpenCode was served (CorrectRoad on X:
// "OpenCode Go free usage limit has been reached" through magpie while
// OpenCode answered). A key Zen turns away as a key (401, 402, 403) is
// asked again signed out, with "public", as before (RetryZenFreePublic).

// ZenFreeOnGo says model, asked on p, is one of Zen's free models on an
// OpenCode Go provider: asked at Zen's free tier, with the user's key. It
// is one models.dev lists at Zen and neither models.dev nor Go's own list
// has at Go. A free model known nowhere is asked at Go, as before, and
// at Zen when Go turns it away (RetryOpenCodeFreeOnZen).
func (p Provider) ZenFreeOnGo(model string) bool {
	if !p.atOpenCodeGo() || !p.OpenCodeFree(model) {
		return false
	}
	if _, zen := catalog.PriceOf("opencode", model); !zen {
		return false
	}
	return len(p.liveByID(model)) == 0
}

// ZenFreeOnGoTarget returns the public Zen URL for an eligible Go request.
// An explicitly configured Zen endpoint retains its configured signer.
func (p Provider) ZenFreeOnGoTarget(u string, proto Protocol, model string) string {
	if proto == Gemini || !p.ZenFreeOnGo(model) {
		return ""
	}
	return openCodeGoToZenFree(u, proto)
}

// SignOpenCodeZenFree signs a request switched from Go to Zen's free tier.
// Keep protocol and routing headers across the switch and select Zen's
// credential independently of Go's custom signer.
func (p Provider) SignOpenCodeZenFree(req *http.Request, proto Protocol) error {
	if err := p.CheckExecutor(req.Context()); err != nil {
		return err
	}
	headers := make(http.Header)
	for _, name := range []string{
		"Accept", "Content-Type", "Anthropic-Version", "Anthropic-Beta",
		"User-Agent", "B3", "Traceparent", "X-Opencode-Client", "X-Opencode-Project",
		"X-Opencode-Session", "X-Opencode-Session-Id", "X-Opencode-Parent-Session-Id",
		"X-Parent-Session-Id", "X-Session-Affinity", "X-Session-Id",
	} {
		if values := valuesFold(req.Header, name); len(values) > 0 {
			headers[name] = values
		}
	}
	key := p.openCodeZenKey(req.Context())
	headers.Set("Authorization", "Bearer "+key)
	if proto == Anthropic {
		headers.Set("X-Api-Key", key)
	}
	OpenCodeSession(headers, req.URL.String())
	req.Header = headers
	OpenCodeFreeAuth(req)
	return nil
}

// openCodeZenKey reuses a plain Go API key. A key superseded by an
// endpoint-specific signer or authorization header stays scoped to Go.
func (p Provider) openCodeZenKey(ctx context.Context) string {
	key := strings.TrimSpace(p.Key)
	if key == "" || p.IsExtension() || p.Account != nil && p.Account.sign != nil {
		return OpenCodeAnonymousKey
	}
	for name := range p.SentHeaders(ctx) {
		switch http.CanonicalHeaderKey(name) {
		case "Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key", "Cookie":
			return OpenCodeAnonymousKey
		}
	}
	return key
}

// zenPublicRefusal is an answer from Zen's free tier that turns the key
// away as a key: 401, 402 (no balance on it) or 403.
func zenPublicRefusal(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden
}

// RetryZenFreePublic asks Zen's free tier again signed out, with
// OpenCode's public key, when it turned away (req, res), a request of an
// OpenCode Go provider's signed with the user's key, as a key (401, 402,
// 403): what OpenCode with no key of the user's sends, and what magpie
// sent before it sent the key. So is one of any OpenCode provider's
// signed with the OpenCode account's token (opencode_account.go). Zen's
// answer to that is returned. Any other request or answer is res as it
// was.
func RetryZenFreePublic(p Provider, proto Protocol, req *http.Request, res *http.Response, do func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	// the OpenCode account's token turned away is refreshed before it
	// goes again (opencode_account.go)
	openCodeAccountRefused(req, res)
	if res == nil || !zenPublicRefusal(res.StatusCode) || req.GetBody == nil || !p.atOpenCodeGo() && !openCodeAccountSent(req) || !zenFreeTier(req) ||
		req.Header.Get("Authorization") == "Bearer "+OpenCodeAnonymousKey {
		return res, nil
	}
	body, err := req.GetBody()
	if err != nil {
		return res, nil
	}
	sent, _ := io.ReadAll(body)
	body.Close()
	again := req.Clone(req.Context())
	again.Body = io.NopCloser(bytes.NewReader(sent))
	again.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(sent)), nil }
	again.ContentLength = int64(len(sent))
	// signed out, OpenCode asks no Console, so nothing it gave the key
	// goes (opencode_console.go)
	openCodeConsoleStrip(again.Header, openCodeSentKey(req))
	again.Header.Set("Authorization", "Bearer "+OpenCodeAnonymousKey)
	if again.Header.Get("x-api-key") != "" || proto == Anthropic {
		again.Header.Set("x-api-key", OpenCodeAnonymousKey)
	}
	got, err := do(again)
	if err != nil {
		return res, nil
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	res.Body.Close()
	return got, nil
}

// withZenFree is ms with Zen's free models added on an OpenCode Go key
// provider, after Go's own; ms itself for any other provider, or when the
// user lists only the models they add by hand.
func (p Provider) withZenFree(ms []catalog.Model) []catalog.Model {
	if p.openCodeCatalog() != "opencode-go" || p.ListsOff() {
		return ms
	}
	var add []catalog.Model
	for _, m := range catalog.ProviderShared("opencode") {
		if !zenFreeModel(m.ID) || catalog.Deprecated("opencode", m.ID) || !p.OpenCodeFree(m.ID) ||
			len(m.OutputModalities) > 0 && !slices.Contains(m.OutputModalities, "text") ||
			slices.ContainsFunc(ms, func(h catalog.Model) bool { return h.ID == m.ID }) {
			continue
		}
		m.Free = true
		add = append(add, m)
	}
	if len(add) == 0 {
		return ms
	}
	return append(slices.Clip(ms), add...)
}
