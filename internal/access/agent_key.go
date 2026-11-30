package access

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yetone/magpie/internal/settings"
)

const (
	managedAgentKeyPrefix = "agent-"
	agentCredentialPrefix = "sk-magpie-agent-"
	retiredAgentKeyPrefix = "retired-agent-"
)

// AgentCredential reports whether a credential was generated for a managed
// profile. Its namespace requires authentication even after the key is gone.
func AgentCredential(secret string) bool {
	return strings.HasPrefix(secret, agentCredentialPrefix)
}

func retiredAgentKeyID(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return retiredAgentKeyPrefix + hex.EncodeToString(digest[:])
}

// RetiredAgentCredential marks a stored fingerprint that is only used to
// refuse an old profile credential.
func (key Key) RetiredAgentCredential() bool {
	return key.Secret == "" && key.Off && strings.HasPrefix(key.ID, retiredAgentKeyPrefix)
}

func credentialRetired(keys []Key, secret string) bool {
	var id string
	for _, key := range keys {
		if !key.RetiredAgentCredential() {
			continue
		}
		if id == "" {
			id = retiredAgentKeyID(secret)
		}
		if key.ID == id {
			return true
		}
	}
	return false
}

// DiscardRetiredCredentials removes stale copies of retired profile keys
// from an owned slice, retaining their retirement records.
func DiscardRetiredCredentials(keys []Key) []Key {
	var retired map[string]bool
	for _, key := range keys {
		if key.RetiredAgentCredential() {
			if retired == nil {
				retired = make(map[string]bool)
			}
			retired[key.ID] = true
		}
	}
	if len(retired) == 0 {
		return keys
	}
	return slices.DeleteFunc(keys, func(k Key) bool {
		return k.Secret != "" && retired[retiredAgentKeyID(k.Secret)]
	})
}

// A legacy or user-chosen profile credential cannot be identified by its
// prefix. Keep only its fingerprint in the same write that retires it.
func retireAgentKey(keys []Key, secret string) []Key {
	if secret == "" || AgentCredential(secret) {
		return keys
	}
	id := retiredAgentKeyID(secret)
	if slices.ContainsFunc(keys, func(k Key) bool { return k.ID == id }) {
		return keys
	}
	return append(keys, Key{ID: id, Off: true})
}

func managedAgentKeyID(owner string) (string, error) {
	digest, err := hex.DecodeString(owner)
	if err != nil || len(digest) != 32 || hex.EncodeToString(digest) != owner {
		return "", errors.New("invalid managed agent key owner")
	}
	return managedAgentKeyPrefix + owner, nil
}

func managedAgentKeyIndex(keys []Key, id string) (int, error) {
	index := slices.IndexFunc(keys, func(k Key) bool { return k.ID == id })
	if index >= 0 && slices.ContainsFunc(keys[index+1:], func(k Key) bool { return k.ID == id }) {
		return -1, errors.New("duplicate managed agent key")
	}
	return index, nil
}

func validAgentKey(key Key, enabled bool) bool {
	return key.Secret != "" && !key.LAN && !key.Browser && key.Issuer == "" && key.Expires.IsZero() &&
		settings.Shared().LANKeyID != key.ID &&
		(!enabled || !key.ReadOnly && key.Admin == "" && !key.Memory && !key.Issues)
}

// AgentKey reads the current credential without changing the key's state.
func AgentKey(owner string) (string, error) {
	id, err := managedAgentKeyID(owner)
	if err != nil {
		return "", err
	}
	mu.Lock()
	defer mu.Unlock()
	keys, err := load()
	if err != nil {
		return "", err
	}
	index, err := managedAgentKeyIndex(keys, id)
	if err != nil {
		return "", err
	}
	if index < 0 || keys[index].Off {
		return "", errors.New("managed agent gateway key is missing or disabled")
	}
	if !validAgentKey(keys[index], true) {
		return "", errors.New("invalid key for the managed agent binding")
	}
	return keys[index].Secret, nil
}

// SetAgentKey enables or disables the named key owned by an agent binding.
// It keeps the user's current model, account and budget settings on that key.
// The supplied owner is the binding's stable SHA-256 identifier.
func SetAgentKey(owner, name string, enabled bool) (string, func() error, error) {
	return setAgentKey(owner, name, enabled, false)
}

// RenewAgentKey enables a binding with a new credential and retains its policy.
func RenewAgentKey(owner, name string) (string, func() error, error) {
	return setAgentKey(owner, name, true, true)
}

func setAgentKey(owner, name string, enabled, renew bool) (string, func() error, error) {
	id, err := managedAgentKeyID(owner)
	if err != nil {
		return "", nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	keys, err := load()
	if err != nil {
		return "", nil, err
	}
	index, err := managedAgentKeyIndex(keys, id)
	if err != nil {
		return "", nil, err
	}
	var before, after Key
	var retired string
	if index < 0 {
		if !enabled {
			return "", nil, nil
		}
		name = strings.TrimSpace(name)
		if name == "" || utf8.RuneCountInString(name) > 120 || strings.ContainsFunc(name, unicode.IsControl) {
			return "", nil, errors.New("invalid managed agent key name")
		}
		token, err := random(24)
		if err != nil {
			return "", nil, err
		}
		after = Key{ID: id, Name: name, Secret: agentCredentialPrefix + token, MCP: []string{NoMCP}}
		keys = append(keys, after)
	} else {
		before = keys[index]
		if !validAgentKey(before, enabled) {
			return "", nil, errors.New("invalid key for the managed agent binding")
		}
		if before.Off == !enabled && !renew {
			return before.Secret, nil, nil
		}
		after = before
		after.Off = !enabled
		if renew {
			token, err := random(24)
			if err != nil {
				return "", nil, err
			}
			after.Secret = agentCredentialPrefix + token
			previous := len(keys)
			keys = retireAgentKey(keys, before.Secret)
			if len(keys) != previous {
				retired = keys[previous].ID
			}
		}
		keys[index] = after
	}
	published, err := json.Marshal(after)
	if err != nil {
		return "", nil, err
	}
	if err := save(keys); err != nil {
		return "", nil, err
	}
	return after.Secret, func() error {
		mu.Lock()
		defer mu.Unlock()
		keys, err := load()
		if err != nil {
			return err
		}
		index, err := managedAgentKeyIndex(keys, id)
		if err != nil || index < 0 {
			return errors.New("managed agent key changed after the binding update")
		}
		current, err := json.Marshal(keys[index])
		if err != nil || !bytes.Equal(current, published) {
			return errors.New("managed agent key changed after the binding update")
		}
		if before.ID == "" {
			keys = slices.Delete(keys, index, index+1)
		} else {
			keys[index] = before
		}
		if retired != "" {
			keys = slices.DeleteFunc(keys, func(key Key) bool { return key.ID == retired && key.RetiredAgentCredential() })
		}
		return save(keys)
	}, nil
}
