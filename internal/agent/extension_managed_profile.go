package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/proc"
)

const managedLauncherFilename = "launcher.json"

type managedLauncherConfig struct {
	Launch     string `json:"launch"`
	GatewayKey string `json:"gatewayKey"`
	ClientKey  string `json:"clientKey"`
}

func managedAgentProfilePath(home, owner string) string {
	// Keep the path short enough for Electron's Unix domain sockets.
	digest := sha256.Sum256([]byte(owner))
	return filepath.Join(home, ".mp-agent-"+hex.EncodeToString(digest[:10]))
}

func (controller *extensionController) managedProfileOwner() string {
	return extensionBindingKey(controller.home, controller.root+"\x00"+controller.item.Plugin, controller.item.Agent.ID)
}

func (controller *extensionController) managesProfile() bool {
	launch := controller.item.Agent.Launch
	return launch != nil && launch.ManagedProfile
}

func (controller *extensionController) hasExternalRegistry() bool {
	launch := controller.item.Agent.Launch
	return launch != nil && launch.ExternalRegistry
}

func (controller *extensionController) launchKey(address string) (string, error) {
	if controller.hasExternalRegistry() || controller.item.Agent.Portal != nil {
		return access.AgentKey(controller.managedProfileOwner())
	}
	return agentKeyAt(controller.item.Agent.ID, address), nil
}

func (controller *extensionController) applyManagedProfile(ctx context.Context, plan *extensionAgentPlan, connected bool) (func() error, error) {
	descriptor := controller.item.Agent
	if descriptor.Portal != nil {
		owner := controller.managedProfileOwner()
		if connected && !plan.before.hasOwner() {
			_, undo, err := access.RenewAgentKey(owner, descriptor.Name)
			return undo, err
		}
		if connected {
			_, err := access.AgentKey(owner)
			return nil, err
		}
		_, undo, err := access.SetAgentKey(owner, descriptor.Name, false)
		return undo, err
	}
	if controller.hasExternalRegistry() {
		if connected && plan.intent != "connect" {
			if plan.packageUpgrade {
				_, err := access.AgentKey(controller.managedProfileOwner())
				return nil, err
			}
			return nil, nil
		}
		if connected && !plan.before.hasOwner() {
			_, undo, err := access.RenewAgentKey(controller.managedProfileOwner(), descriptor.Name)
			return undo, err
		}
		_, undo, err := access.SetAgentKey(controller.managedProfileOwner(), descriptor.Name, connected)
		return undo, err
	}
	if !controller.managesProfile() {
		return nil, nil
	}
	owner := controller.managedProfileOwner()
	if !connected {
		_, undo, err := access.SetAgentKey(owner, descriptor.Name, false)
		return undo, err
	}
	connect := plan.intent == "connect"
	if !connect && (plan.intent != "sync" || plan.before.PackageRevision == plan.runtime.entry.Revision) {
		return nil, nil
	}
	executable, err := plan.runtime.manager.AgentExecutable(ctx, plan.runtime.entry, descriptor)
	if err != nil {
		return nil, err
	}
	return prepareManagedAgentProfile(ctx, controller.home, owner, descriptor.Name, connect, func(ctx context.Context, directory string) error {
		if err := proc.CommandContext(ctx, executable, "--prepare-managed-profile", directory).Run(); err != nil {
			return fmt.Errorf("prepare the installed %s profile: %w", descriptor.Name, err)
		}
		return nil
	})
}

func (controller *extensionController) finishExternalRegistryDisconnect(ctx context.Context, runtime *extensionAgentRuntime) error {
	descriptor := controller.item.Agent
	if !controller.hasExternalRegistry() || len(descriptor.Launch.DisconnectArgs) == 0 {
		return nil
	}
	executable, err := runtime.manager.AgentExecutable(ctx, runtime.entry, descriptor)
	if err == nil {
		cleanup, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		command := proc.CommandContext(cleanup, executable, descriptor.Launch.DisconnectArgs...)
		command.Env = []string{"HOME=" + controller.home, "XDG_DATA_HOME=" + os.Getenv("XDG_DATA_HOME")}
		err = command.Run()
	}
	if err != nil {
		return fmt.Errorf("%s was disconnected, but its original local sign-in needs recovery: %w", descriptor.Name, err)
	}
	return nil
}

func readManagedLauncher(root *os.Root) ([]byte, error) {
	info, err := root.Lstat(managedLauncherFilename)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	const limit = 16 << 10
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 ||
		!privateProfileEntry(info, true) || info.Size() > limit {
		return nil, errors.New("managed agent launcher settings are not a private file")
	}
	file, err := root.Open(managedLauncherFilename)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, info) || !privateProfileEntry(opened, true) {
		return nil, errors.New("managed agent launcher settings changed during open")
	}
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(body) == 0 || len(body) > limit || !utf8.Valid(body) {
		return nil, errors.New("managed agent launcher settings could not be read")
	}
	return body, nil
}

func managedProfileRoot(dir string, expected fs.FileInfo) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !privateProfileEntry(info, false) ||
		expected != nil && !os.SameFile(info, expected) {
		return nil, errors.New("managed agent profile is not the expected private directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(opened, info) {
		root.Close()
		return nil, errors.New("managed agent profile directory changed during open")
	}
	return root, nil
}

func decodeManagedLauncher(body []byte, dir string) (managedLauncherConfig, error) {
	var config managedLauncherConfig
	scan := json.NewDecoder(bytes.NewReader(body))
	decode := json.NewDecoder(bytes.NewReader(body))
	decode.DisallowUnknownFields()
	if extensionBindingJSONValue(scan, 0) != nil || scan.Decode(new(any)) != io.EOF ||
		decode.Decode(&config) != nil || config.Launch != filepath.Join(dir, "desktop", "launch.json") ||
		!validManagedClientKey(config.ClientKey) || config.GatewayKey == "" || config.ClientKey == config.GatewayKey {
		return managedLauncherConfig{}, errors.New("invalid managed agent launcher settings")
	}
	return config, nil
}

func (controller *extensionController) managedLauncher() ([]byte, error) {
	owner := controller.managedProfileOwner()
	dir := managedAgentProfilePath(controller.home, owner)
	root, err := managedProfileRoot(dir, nil)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	body, err := readManagedLauncher(root)
	if err != nil {
		return nil, err
	}
	config, err := decodeManagedLauncher(body, dir)
	if err != nil {
		return nil, err
	}
	key, err := access.AgentKey(owner)
	if err != nil {
		return nil, err
	}
	if config.GatewayKey != key {
		return nil, extension.ErrActionChanged
	}
	return body, nil
}

func (controller *extensionController) refreshManagedProfileKey(ctx context.Context, before extensionBindingRecord, checkOwner func() error) ([]byte, error) {
	body, err := controller.managedLauncher()
	if !errors.Is(err, extension.ErrActionChanged) {
		return body, err
	}
	unlock, err := extensionBindingLock(ctx, controller.home, controller.target(), false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, err := controller.read(ctx)
	if err != nil {
		return nil, err
	}
	if current.Phase != "owned" || current.Revision != before.Revision {
		return nil, extension.ErrActionChanged
	}
	if err := checkOwner(); err != nil {
		return nil, err
	}
	undo, err := prepareManagedAgentProfile(ctx, controller.home, controller.managedProfileOwner(), "", false, nil)
	if err != nil {
		return nil, errors.Join(err, undoManagedAgentEffect(undo))
	}
	return controller.managedLauncher()
}

// prepareManagedAgentProfile changes only the private launcher configuration and
// its owned gateway key. Preparation is safe to repeat with an enrolled app.
func prepareManagedAgentProfile(ctx context.Context, home, owner, name string, connect bool, prepare func(context.Context, string) error) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := managedAgentProfilePath(home, owner)
	if connect {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !privateProfileEntry(info, false) {
		return nil, errors.New("managed agent profile is not a private directory")
	}
	checkDirectory := func() error {
		opened, err := os.Lstat(dir)
		if err != nil || !os.SameFile(opened, info) || opened.Mode().Perm() != 0o700 ||
			!privateProfileEntry(opened, false) {
			return errors.New("managed agent profile directory changed")
		}
		return nil
	}
	open := func() (*os.Root, error) {
		return managedProfileRoot(dir, info)
	}
	check := func(root *os.Root, expected []byte) error {
		if err := checkDirectory(); err != nil {
			return err
		}
		current, err := readManagedLauncher(root)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, expected) {
			return errors.New("managed agent launcher settings changed")
		}
		return nil
	}
	root, err := open()
	if err != nil {
		return nil, err
	}
	before, err := readManagedLauncher(root)
	root.Close()
	if err != nil {
		return nil, err
	}
	var desired managedLauncherConfig
	if before == nil && connect {
		desired = managedLauncherConfig{Launch: filepath.Join(dir, "desktop", "launch.json"), ClientKey: rand.Text()}
	} else if desired, err = decodeManagedLauncher(before, dir); err != nil {
		return nil, err
	}
	if prepare != nil {
		if !connect {
			if _, err := access.AgentKey(owner); err != nil {
				return nil, err
			}
		}
		if err := prepare(ctx, dir); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var undoKey func() error
	if connect {
		desired.GatewayKey, undoKey, err = access.SetAgentKey(owner, name, true)
	} else {
		desired.GatewayKey, err = access.AgentKey(owner)
	}
	if err != nil {
		return nil, err
	}
	if desired.ClientKey == desired.GatewayKey {
		return undoKey, errors.New("managed agent requires a separate local session key")
	}
	after, err := json.Marshal(desired)
	if err != nil {
		return undoKey, err
	}
	after = append(after, '\n')
	write := func(expected, body []byte) (bool, error) {
		root, err := open()
		if err != nil {
			return false, err
		}
		defer root.Close()
		if err := check(root, expected); err != nil {
			return false, err
		}
		if bytes.Equal(expected, body) {
			return false, nil
		}
		return extension.WritePrivateActionFile(root, managedLauncherFilename, body, func() error {
			return check(root, expected)
		})
	}
	published, publishErr := write(before, after)
	return func() error {
		var restore error
		switch {
		case !published:
		case before != nil:
			_, restore = write(after, before)
		default:
			var root *os.Root
			if root, restore = open(); restore == nil {
				defer root.Close()
				if restore = check(root, after); restore == nil {
					restore = root.Remove(managedLauncherFilename)
				}
			}
		}
		return errors.Join(restore, undoManagedAgentEffect(undoKey))
	}, publishErr
}

func validManagedClientKey(key string) bool {
	return len(key) >= 24 && len(key) <= 256 && strings.Trim(key, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

func undoManagedAgentEffect(undo func() error) error {
	if undo == nil {
		return nil
	}
	return undo()
}
