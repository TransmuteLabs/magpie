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

// Order external disk observations without holding up cache operations
// while a settings file is being read.
var requestTextReadMu sync.Mutex

var requestTextInvalidators []func()

// OnRequestTextInvalidated registers a cache cleanup at initialization.
// It must not read settings or perform I/O.
func OnRequestTextInvalidated(clear func()) {
	requestTextInvalidators = append(requestTextInvalidators, clear)
}

// ReadRequestTextPolicy reads strictly, even inside a held request.
func ReadRequestTextPolicy() RequestTextPolicy {
	requestTextReadMu.Lock()
	defer requestTextReadMu.Unlock()
	settingsPublicationMu.RLock()
	defer settingsPublicationMu.RUnlock()
	current, err := readCurrentSettingsWith(readCurrentSettingsFile)
	requestText.Lock()
	defer requestText.Unlock()
	if err != nil {
		return publishRequestTextPolicy(true, requestText.policy.generation)
	}
	if current == nil {
		return publishRequestTextPolicy(false, "")
	}
	return publishRequestTextPolicy(current.HideRequestText, current.RequestTextGeneration)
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
