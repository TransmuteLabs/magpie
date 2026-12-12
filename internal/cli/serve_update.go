package cli

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
	"github.com/yetone/magpie/internal/update"
)

// serveUpdating is an update serve was asked for and is putting in.
var serveUpdating atomic.Bool

// servePutIn downloads rel and puts it in where serve runs from, never
// asking for a password (nobody is there to type it); a var for tests.
var servePutIn = func(ctx context.Context, rel *update.Release, app, exe string) error {
	if app != "" {
		staged, err := update.Stage(ctx, rel, app)
		if err != nil {
			return err
		}
		return update.Install(staged, app)
	}
	staged, err := update.StageBinary(ctx, rel)
	if err != nil {
		return err
	}
	return update.InstallBinary(staged, exe)
}

// serveLatest is update.Latest; a var for tests.
var serveLatest = update.Latest

// serveWhere is where serve puts an update in: its app or its program,
// or, out's State set, why it can't (a package manager's copy, a
// container, a folder it can't write, follow nil).
func serveWhere(follow *serveFollow) (app, exe string, out provider.RemoteUpdate) {
	app = update.Bundle()
	exe, err := updateExecutable()
	switch {
	case follow == nil || err != nil:
		return "", "", provider.RemoteUpdate{State: "unsupported", Why: "not-writable"}
	case app != "":
		if update.Stuck(app) != "" || !update.Writable(filepath.Dir(app)) {
			return "", "", provider.RemoteUpdate{State: "unsupported", Why: "not-writable"}
		}
	default:
		if p := updatePackagedBy(exe); p != nil {
			return "", "", provider.RemoteUpdate{State: "unsupported", Why: "package", Manager: p.Name(), Command: p.Command()}
		}
		if !update.Writable(filepath.Dir(exe)) {
			if updateInContainer() {
				return "", "", provider.RemoteUpdate{State: "unsupported", Why: "container"}
			}
			return "", "", provider.RemoteUpdate{State: "unsupported", Why: "not-writable"}
		}
	}
	return app, exe, provider.RemoteUpdate{}
}

// serveUpdateAsked answers provider.RemoteUpdatePath for `magpie serve`,
// as the app's updater does (gui's updateAsked): another magpie using
// this one as its Remote magpie updated to want. The new version is put
// in where serve runs from, and serve restarts into it once the gateway
// is idle (serveFollow). Unattended, it never asks for a password: a
// folder it can't write is said, as is a container (whose image is
// pulled instead) and a package manager's copy. Follow nil is a serve
// that couldn't tell its own program, which wouldn't restart.
func serveUpdateAsked(ctx context.Context, follow *serveFollow, busy func() gateway.Busy) func(want string) provider.RemoteUpdate {
	return func(want string) provider.RemoteUpdate {
		switch {
		case !update.Released(version):
			return provider.RemoteUpdate{State: "unsupported", Why: "source"}
		case !update.Newer(want, version):
			return provider.RemoteUpdate{State: "current"}
		}
		s := settings.Load()
		if s.NoAutoUpdate || s.NoAutoDownload {
			return provider.RemoteUpdate{State: "off"}
		}
		app, exe, out := serveWhere(follow)
		var hook update.Hook
		if out.State != "" {
			// A container without a writable executable can redeploy after
			// the same version check and idle wait as an automatic update.
			hook = update.HookOf(s)
			if update.Bundle() != "" || !updateInContainer() || !hook.On() || out.Why == "package" {
				return out
			}
		}
		if !serveUpdating.CompareAndSwap(false, true) {
			return provider.RemoteUpdate{State: "updating"}
		}
		go func() {
			defer serveUpdating.Store(false)
			ctx, cancel := context.WithTimeout(ctx, time.Hour)
			defer cancel()
			rel, err := serveLatest(ctx)
			if err != nil {
				log.Println("update asked by a magpie using this one:", err)
				return
			}
			if !update.Newer(rel.Version, version) {
				return
			}
			if hook.On() {
				serveContainerUpdate(ctx, busy, rel.Version)
				return
			}
			if err := servePutIn(ctx, rel, app, exe); err != nil {
				log.Println("update asked by a magpie using this one:", err)
				return
			}
			log.Printf("updated to %s, asked by a magpie using this one; restarting once idle", rel.Version)
		}()
		return provider.RemoteUpdate{State: "updating"}
	}
}

// A redeploy replaces the container rather than the binary on disk, so
// there is no serveFollow restart to wait for in-flight requests afterward.
func serveContainerUpdate(ctx context.Context, busy func() gateway.Busy, latest string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		b := busy()
		if !b.Any() && time.Since(b.Last) >= serveIdleSettle {
			s := settings.Shared()
			if ctx.Err() == nil && !s.NoAutoUpdate && !s.NoAutoDownload {
				update.FireHook(update.HookOf(s), latest, version, false)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// servePusher takes an update another magpie pushes to serve
// (update.PushPath, KaCli on Discord): its file, checked as a download
// from the feed is, put in where serve runs from (servePutIn reads the
// pushed copy, never the network), and serve restarts into it once the
// gateway is idle (serveFollow). A push is the owner's own ask, so
// Settings' automatic updates turned off here don't hold it back.
type servePusher struct{ follow *serveFollow }

func (s servePusher) PushAsset() (string, provider.RemoteUpdate) {
	if !update.Released(version) {
		return "", provider.RemoteUpdate{State: "unsupported", Why: "source"}
	}
	app, _, out := serveWhere(s.follow)
	switch {
	case out.State != "":
		return "", out
	case app != "":
		return update.AppAsset(), out
	}
	return update.BinaryAsset(), out
}

func (s servePusher) TakePush(ctx context.Context, rel *update.Release) error {
	app, exe, out := serveWhere(s.follow)
	if out.State != "" {
		return errors.New("this magpie can't replace itself where it runs")
	}
	if !serveUpdating.CompareAndSwap(false, true) {
		return errors.New("an update is already being put in there; push again once it is in")
	}
	defer serveUpdating.Store(false)
	if err := servePutIn(ctx, rel, app, exe); err != nil {
		return err
	}
	log.Printf("updated to %s, pushed from a magpie using this one; restarting once idle", rel.Version)
	return nil
}
