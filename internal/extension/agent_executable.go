package extension

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	sdk "github.com/yetone/magpie/pkg/extension"
)

// AgentExecutablePath checks active module ownership, revision, enable
// generation, manifest equality, and recorded file inventory for descriptor's
// declared packaged executable without hashing the package on disk.
func (m *Manager) AgentExecutablePath(ctx context.Context, entry Installed, descriptor sdk.AgentDescriptor) (string, error) {
	return m.resolveAgentExecutable(ctx, entry, descriptor, false)
}

// AgentExecutable performs the ownership and inventory checks of
// AgentExecutablePath and verifies the installed package digests and
// executable mode on disk before returning the resolved absolute path.
func (m *Manager) AgentExecutable(ctx context.Context, entry Installed, descriptor sdk.AgentDescriptor) (string, error) {
	return m.resolveAgentExecutable(ctx, entry, descriptor, true)
}

func (m *Manager) resolveAgentExecutable(ctx context.Context, entry Installed, descriptor sdk.AgentDescriptor, verify bool) (string, error) {
	if ctx == nil {
		return "", ErrActionChanged
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if m == nil || m.catalog == nil || m.isClosed() {
		return "", errContributionRevoked
	}
	if descriptor.Launch == nil || descriptor.Launch.Executable == "" {
		return "", errors.New("agent does not declare a packaged executable")
	}
	matched := false
	for _, actual := range entry.Manifest.Agents {
		if sameAgentDescriptor(actual, descriptor) {
			matched = true
			break
		}
	}
	if !matched {
		return "", ErrActionChanged
	}
	current, err := m.ActiveModule(ctx, entry.Manifest.ID)
	if err != nil {
		return "", err
	}
	if current.Revision != entry.Revision || current.Directory != entry.Directory ||
		current.EnableGeneration != entry.EnableGeneration || !catalogSameManifest(current.Manifest, entry.Manifest) {
		return "", ErrActionChanged
	}
	if _, exists := current.Files[descriptor.Launch.Executable]; !exists {
		return "", errors.New("extension inventory has no declared agent executable")
	}
	if verify {
		if err := m.catalog.verify(ctx, current); err != nil {
			return "", err
		}
	}
	resolved := filepath.Join(m.root, filepath.FromSlash(current.Directory), filepath.FromSlash(descriptor.Launch.Executable))
	if !filepath.IsAbs(resolved) {
		return "", errors.New("resolved agent executable path is not absolute")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return resolved, nil
}

func sameAgentDescriptor(first, second sdk.AgentDescriptor) bool {
	left, leftErr := json.Marshal(first)
	right, rightErr := json.Marshal(second)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}
