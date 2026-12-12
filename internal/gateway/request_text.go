package gateway

// Show request content (llxth1 on X): the Routing page showed what the
// last requests said — the context window card's text and reply, and the
// Request and response of the last 40 calls, which the Gateway page's
// Recent calls show too. With Settings › Privacy's Show request content
// off (settings' HideRequestText) magpie keeps none of it in memory: the
// trace keeps no request's body for its text (keepPromptBody), the Recent-calls
// ring keeps a call's metadata and headers but not its bodies (record),
// and the switch invalidates both caches. The request archive has its own switch.
//
// In gateway mode (magpie web serving other computers' agents) it is off
// unless the user turned it on themselves (settings' ShowRequestText;
// TuChuan9527 on X): the people sending requests through a shared gateway
// didn't agree to its admin reading their prompts, and the default left
// every one of them on the Gateway and Routing pages.

import (
	"context"
	"runtime"
	"sync"
	"weak"

	"github.com/yetone/magpie/internal/settings"
)

type requestTextKey struct{}

func withRequestText(ctx context.Context) (context.Context, *settings.RequestTextPolicy) {
	if policy := requestTextOf(ctx); policy != nil {
		return ctx, policy
	}
	policy := settings.ReadRequestTextPolicy()
	return context.WithValue(ctx, requestTextKey{}, &policy), &policy
}

func requestTextOf(ctx context.Context) *settings.RequestTextPolicy {
	policy, _ := ctx.Value(requestTextKey{}).(*settings.RequestTextPolicy)
	return policy
}

// HidesRequestText reports whether request previews are hidden.
func HidesRequestText() bool {
	return settings.ReadRequestTextPolicy().Hidden
}

// The registry lets an off transition release both caches even when the
// gateway is idle, without keeping ended servers alive.
var requestTextServers struct {
	sync.Mutex
	live map[weak.Pointer[Server]]struct{}
}

func init() {
	settings.OnRequestTextInvalidated(func() {
		lastArchived.Lock()
		lastArchived.dropLocked()
		lastArchived.Unlock()

		requestTextServers.Lock()
		defer requestTextServers.Unlock()
		for ref := range requestTextServers.live {
			if s := ref.Value(); s != nil {
				s.forgetRequestText()
			}
		}
	})
}

func registerRequestTextServer(s *Server) {
	ref := weak.Make(s)
	requestTextServers.Lock()
	if requestTextServers.live == nil {
		requestTextServers.live = make(map[weak.Pointer[Server]]struct{})
	}
	requestTextServers.live[ref] = struct{}{}
	requestTextServers.Unlock()
	runtime.AddCleanup(s, func(ref weak.Pointer[Server]) {
		requestTextServers.Lock()
		delete(requestTextServers.live, ref)
		requestTextServers.Unlock()
	}, ref)
}

// dropBodies lets go of every request body the trace keeps for its text,
// and of the pictures they held.
func (t *trace) dropBodies() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, b := range t.bodies {
		letGoImages(b.images)
	}
	clear(t.bodies)
	t.bodies = nil
}

// withoutText is c without what its request and reply said.
func withoutText(c Call) Call {
	c.RequestBody, c.ResponseBody = "", ""
	c.RequestTruncated, c.ResponseTruncated = false, false
	c.maskIn = nil
	return c
}

// forgetRingText takes the bodies out of every call in the Recent-calls
// ring; s.mu is held.
func (s *Server) forgetRingText() {
	for i := range s.recent {
		s.recent[i] = withoutText(s.recent[i])
	}
}

// forgetRequestText lets go of every request's content magpie keeps in
// memory: the trace's bodies and the ring's.
func (s *Server) forgetRequestText() {
	s.trace.dropBodies()
	s.mu.Lock()
	s.forgetRingText()
	s.mu.Unlock()
}
