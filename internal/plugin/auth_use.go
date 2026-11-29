package plugin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/yetone/magpie/internal/filelock"
)

var errCommunitySubscriptionBusy = errors.New("the community subscription is busy; try again when its current operations finish")

func GuardCommunitySubscription(ctx context.Context, provider string) (func(), error) {
	return guardCommunitySubscription(ctx, AuthPath(), provider)
}

func guardCommunitySubscription(ctx context.Context, path, provider string) (func(), error) {
	release, err := lockCommunitySubscription(ctx, path, provider, true)
	if err != nil {
		return nil, err
	}
	if err := checkCommunitySubscription(ctx, path, provider); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func GuardCommunitySubscriptionPackage(ctx context.Context, providers []string) (func(), error) {
	return guardCommunitySubscriptionPackage(ctx, AuthPath(), providers)
}

func guardCommunitySubscriptionPackage(ctx context.Context, path string, providers []string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selected := make([]string, 0, len(providers))
	for _, provider := range providers {
		if provider != "" && ProviderOf(provider) == provider {
			selected = append(selected, provider)
		}
	}
	slices.Sort(selected)
	selected = slices.Compact(selected)
	if len(selected) == 0 {
		return func() {}, nil
	}
	releases := make([]func(), 0, len(selected))
	releaseAll := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, provider := range selected {
		release, err := lockCommunitySubscription(ctx, path, provider, true)
		if err != nil {
			releaseAll()
			return nil, err
		}
		releases = append(releases, release)
	}
	pending, err := pendingCommunitySubscriptions(ctx, path)
	if err != nil {
		releaseAll()
		return nil, err
	}
	for _, provider := range selected {
		if pending[provider] {
			releaseAll()
			return nil, errCommunitySubscriptionOwned
		}
	}
	return releaseAll, nil
}

func lockCommunitySubscription(ctx context.Context, path, provider string, shared bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if provider == "" || ProviderOf(provider) != provider {
		return nil, errors.New("select a source provider")
	}
	lock := fmt.Sprintf("%s.use-%x.lock", path, sha256.Sum256([]byte(provider)))
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
			return nil, err
		}
		file, err = os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("locking community subscription use: %w", err)
	}
	try := filelock.TryLock
	if shared {
		try = filelock.TryShared
	}
	held, err := try(file)
	if err == nil && held {
		info, statErr := file.Stat()
		if statErr == nil && info.Mode().IsRegular() && sameAuthFile(lock, info) {
			return func() {
				filelock.Unlock(file)
				_ = file.Close()
			}, nil
		}
		err = errors.New("community subscription use lock changed")
	}
	_ = file.Close()
	if err != nil {
		return nil, fmt.Errorf("locking community subscription use: %w", err)
	}
	return nil, errCommunitySubscriptionBusy
}

func (h *host) authUseLoop() {
	defer close(h.authUseDone)
	held := map[string]func(){}
	defer func() {
		_ = h.wait()
		for _, release := range held {
			release()
		}
	}()
	for {
		select {
		case <-h.ctx.Done():
			return
		case request := <-h.authUseRequests:
			reply := authStoreReply{ID: request.ID}
			if request.Release {
				if release := held[request.Use]; release != nil {
					release()
					delete(held, request.Use)
				}
			} else if request.Use == "" || request.Version != "" || request.Records != nil || held[request.Use] != nil || len(held) >= callLimit() {
				reply.Error = "invalid community subscription use request"
			} else {
				release, err := guardCommunitySubscription(h.ctx, h.authPath, request.Use)
				if err != nil {
					reply.Error = err.Error()
				} else {
					held[request.Use] = release
				}
			}
			if h.replyAuthStore(reply) != nil {
				return
			}
		}
	}
}
