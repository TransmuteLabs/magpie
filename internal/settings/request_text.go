package settings

import "sync"

// RequestTextPolicy identifies the current period during which request
// previews can be retained. A hidden period invalidates every earlier reader.
type RequestTextPolicy struct {
	epoch      uint64
	generation string
	Hidden     bool
}

var requestText struct {
	sync.RWMutex
	policy RequestTextPolicy
}

// Only readers registered before a batch starts can share its observation.
var requestTextReads requestTextReadQueue

type requestTextReadQueue struct {
	mu      sync.Mutex
	active  bool
	pending *requestTextReadBatch
}

type requestTextReadBatch struct {
	ready  chan struct{}
	done   chan struct{}
	policy RequestTextPolicy
}

func (q *requestTextReadQueue) join() (batch *requestTextReadBatch, leader bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != nil {
		return q.pending, false
	}
	batch = &requestTextReadBatch{
		ready: make(chan struct{}), done: make(chan struct{}),
		policy: RequestTextPolicy{Hidden: true},
	}
	q.pending = batch
	if !q.active {
		q.active = true
		close(batch.ready)
	}
	return batch, true
}

func (q *requestTextReadQueue) run(batch *requestTextReadBatch, read func() RequestTextPolicy) {
	<-batch.ready
	q.mu.Lock()
	q.pending = nil
	q.mu.Unlock()

	defer func() {
		close(batch.done)
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.pending == nil {
			q.active = false
		} else {
			close(q.pending.ready)
		}
	}()
	batch.policy = read()
}

var requestTextInvalidators []func()

// OnRequestTextInvalidated registers a cache cleanup at initialization.
// It must not read settings or perform I/O.
func OnRequestTextInvalidated(clear func()) {
	requestTextInvalidators = append(requestTextInvalidators, clear)
}

// ReadRequestTextPolicy reads strictly, even inside a held request.
func ReadRequestTextPolicy() RequestTextPolicy {
	batch, leader := requestTextReads.join()
	if leader {
		requestTextReads.run(batch, readRequestTextPolicy)
	}
	<-batch.done
	return batch.policy
}

// RequestTextGateway returns whether the web page is served and whether
// it would run in gateway mode without a saved choice. The GUI sets it at init.
var RequestTextGateway = func() (web, automatic bool) { return false, false }

func readRequestTextPolicy() RequestTextPolicy {
	// Agent discovery can itself read settings. Do it outside the locks,
	// then take the explicit mode and both privacy switches from one file.
	web, automatic := RequestTextGateway()
	settingsPublicationMu.RLock()
	defer settingsPublicationMu.RUnlock()
	current, err := readCurrentSettingsWith(readCurrentSettingsFile)
	requestText.Lock()
	defer requestText.Unlock()
	if err != nil {
		return publishRequestTextPolicy(true, requestText.policy.generation)
	}
	if current == nil {
		return publishRequestTextPolicy(web && automatic, "")
	}
	gateway := web && (current.GatewayMode == "on" || current.GatewayMode != "off" && automatic)
	hidden := current.HideRequestText || gateway && !current.ShowRequestText
	return publishRequestTextPolicy(hidden, current.RequestTextGeneration)
}

func publishRequestTextPolicy(hidden bool, generation string) RequestTextPolicy {
	purge := hidden && !requestText.policy.Hidden || generation != requestText.policy.generation
	if purge {
		requestText.policy.epoch++
	}
	requestText.policy.Hidden = hidden
	requestText.policy.generation = generation
	if purge {
		for _, invalidate := range requestTextInvalidators {
			invalidate()
		}
	}
	return requestText.policy
}

// Use permits a short cache operation only if this policy still allows it.
// The callback must not read settings or perform I/O.
func (p RequestTextPolicy) Use(use func()) bool {
	requestText.RLock()
	defer requestText.RUnlock()
	if p.Hidden || p != requestText.policy {
		return false
	}
	if use != nil {
		use()
	}
	return true
}
