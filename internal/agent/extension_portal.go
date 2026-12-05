package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"sync"

	"github.com/yetone/magpie/internal/extension"
	"github.com/yetone/magpie/internal/gateway"
	sdk "github.com/yetone/magpie/pkg/extension"
)

func init() {
	gateway.RegisterAgentPortalResolver(resolveAgentPortal)
}

func newAgentPortalKey(prefix string) string {
	var entropy [24]byte
	rand.Read(entropy[:])
	return prefix + base64.RawURLEncoding.EncodeToString(entropy[:])
}

func validAgentPortalKey(prefix, key string) bool {
	if prefix == "" || len(key) != len(prefix)+32 || key[:len(prefix)] != prefix {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(key[len(prefix):])
	return err == nil && len(decoded) == 24
}

func checkAgentPortalPlan(action *extension.ActionPlan, record extensionBindingRecord, intent string) error {
	preview := action.Preview()
	if preview.Binding == nil || preview.Binding.Connected != (intent != "disconnect") {
		return errors.New("agent portal plan has no matching binding transition")
	}
	planned := action.PlannedSnapshots()
	if intent == "disconnect" {
		if !slices.EqualFunc(record.Before, planned, func(before, after extension.ActionSettingFile) bool {
			return before.Path == after.Path && before.Mode == after.Mode && before.Exists == after.Exists && bytes.Equal(before.Body, after.Body)
		}) {
			return errors.New("agent portal disconnect must restore the original files")
		}
		return nil
	}
	if preview.Binding.Values["model"] == "" {
		return errors.New("agent portal requires a selected model or routing group")
	}
	for _, file := range planned {
		if file.Exists && file.Mode != 0o600 {
			return errors.New("agent portal files must be private")
		}
	}
	return nil
}

func findAgentPortal(ctx context.Context, home, id string) (extensionBindingRecord, error) {
	ledger, err := extensionBindingObserve(ctx)
	if err != nil {
		return extensionBindingRecord{}, err
	}
	var found extensionBindingRecord
	for _, record := range ledger.Records {
		if record.Agent != id || !extensionSameHome(home, record.Home) || record.Descriptor.Portal == nil || record.Phase != "owned" {
			continue
		}
		if found.Revision != 0 {
			return extensionBindingRecord{}, errors.New("ambiguous agent portal owner")
		}
		found = record
	}
	if found.Revision == 0 {
		return found, errors.New("agent portal is not connected")
	}
	return found, nil
}

func portalBackendDigest(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:])
}

func validPortalBackendDigest(value string) bool {
	digest, err := hex.DecodeString(value)
	return err == nil && len(digest) == sha256.Size
}

func sameAgentPortalAuthority(first, second extensionBindingRecord) bool {
	return first.Phase == "owned" && second.Phase == "owned" &&
		first.Plugin == second.Plugin && first.Agent == second.Agent &&
		first.PackageRevision == second.PackageRevision && first.ConfigVersion == second.ConfigVersion &&
		first.PortalKey == second.PortalKey && first.Values["model"] == second.Values["model"] &&
		extensionBindingSameDescriptor(first.Descriptor, second.Descriptor)
}

// advancePortalBackend serializes a changed access key against both binding
// writes and all configure calls using the previous revision.
func (controller *extensionController) advancePortalBackend(ctx context.Context, expected extensionBindingRecord) error {
	unlock, err := extensionBindingLock(ctx, controller.home, controller.target(), false)
	if err != nil {
		return err
	}
	defer unlock()
	release, err := extensionBindingLock(ctx, "", "ledger", false)
	if err != nil {
		return err
	}
	defer release()
	ledger, err := extensionBindingRead()
	if err != nil {
		return err
	}
	id := extensionBindingKey(controller.home, expected.Plugin, expected.Agent)
	current := ledger.Records[id]
	if !sameAgentPortalAuthority(expected, current) {
		return extension.ErrActionChanged
	}
	backend, err := controller.launchKey("")
	if err != nil {
		return err
	}
	digest := portalBackendDigest(backend)
	if current.PortalBackendDigest == digest {
		return nil
	}
	if current.Revision != expected.Revision {
		return extension.ErrActionChanged
	}
	if current.Revision == ^uint64(0) {
		return errors.New("agent portal binding revision exhausted")
	}
	current.Revision++
	current.PortalBackendDigest = digest
	ledger.Records[id] = current
	return extensionBindingWrite(ledger)
}

func resolveAgentPortal(ctx context.Context, manager *extension.Manager, id, address string) (gateway.AgentPortalTarget, error) {
	return resolveAgentPortalRevision(ctx, manager, id, address, nil)
}

func resolveAgentPortalRevision(ctx context.Context, manager *extension.Manager, id, address string, refreshed *extensionBindingRecord) (gateway.AgentPortalTarget, error) {
	home, _ := homes()
	record, err := findAgentPortal(ctx, home, id)
	if err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	controller := newExtensionController(home, manager, ExtensionAgent{Plugin: record.Plugin, Agent: record.Descriptor}, nil)
	if err := controller.checkRoot(); err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	unlock, err := extensionBindingLock(ctx, home, controller.target(), true)
	if err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	admitted := sync.OnceFunc(unlock)
	release := admitted
	defer func() {
		if release != nil {
			release()
		}
	}()
	current, err := controller.read(ctx)
	if err != nil || !sameAgentPortalAuthority(record, current) ||
		refreshed != nil && !sameAgentPortalAuthority(*refreshed, current) {
		return gateway.AgentPortalTarget{}, extension.ErrActionChanged
	}
	if err := extension.ActionSnapshotsMatch(ctx, home, current.Applied); err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	backend, err := controller.launchKey(address)
	if err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	if current.PortalBackendDigest != portalBackendDigest(backend) {
		if refreshed != nil {
			return gateway.AgentPortalTarget{}, extension.ErrActionChanged
		}
		admitted()
		if err := controller.advancePortalBackend(ctx, current); err != nil {
			return gateway.AgentPortalTarget{}, err
		}
		return resolveAgentPortalRevision(ctx, manager, id, address, &current)
	}
	lease, err := manager.AcquireRevision(ctx, current.Plugin, current.PackageRevision, current.ConfigVersion)
	if err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	release = func() { lease.Close(); admitted() }
	if lease.Revision() != current.PackageRevision || lease.ConfigVersion() != current.ConfigVersion ||
		!slices.ContainsFunc(lease.Manifest().Agents, func(agent sdk.AgentDescriptor) bool {
			return extensionBindingSameDescriptor(agent, current.Descriptor)
		}) {
		return gateway.AgentPortalTarget{}, extension.ErrActionChanged
	}
	call := sdk.AgentPortalConfigure{
		Revision: strconv.FormatUint(current.Revision, 10), Gateway: gateway.AgentURL(address, id),
		GatewayKey: backend, PortalKey: current.PortalKey, Model: current.Values["model"],
	}
	target, serviceContext, err := lease.ConfigureAgentPortal(ctx, id, call)
	if err != nil {
		return gateway.AgentPortalTarget{}, err
	}
	check := func() error {
		if err := lease.CheckCurrent(serviceContext); err != nil {
			return err
		}
		key, err := controller.launchKey(address)
		if err != nil || key != backend {
			return extension.ErrActionChanged
		}
		return nil
	}
	result := gateway.AgentPortalTarget{Endpoint: target, Context: serviceContext, Check: check, Admitted: admitted, Release: release}
	release = nil
	return result, nil
}
