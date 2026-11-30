package access

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRetiredProfileCredentialOverridesStaleRecord(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	stale := Key{ID: "fixture-stale", Secret: "fixture-previous-profile-value"}
	peer := Key{ID: "fixture-peer", Secret: "fixture-independent-value"}
	marker := Key{ID: retiredAgentKeyID(stale.Secret), Off: true}
	if err := Restore([]Key{stale, peer}); err != nil {
		t.Fatal(err)
	}
	who, err := Check(stale.Secret)
	if err != nil {
		t.Fatal(err)
	}
	// An older store can still contain both records.
	if err := save([]Key{stale, peer, marker}); err != nil {
		t.Fatal(err)
	}
	var refused *Refused
	if _, err := Check(stale.Secret); !errors.As(err, &refused) || !refused.AgentProfile {
		t.Errorf("retired profile was not refused: %v", err)
	}
	if Current(who) || On(stale.ID) {
		t.Error("previously admitted profile remains current after retirement")
	}
	if _, err := Check(peer.Secret); err != nil {
		t.Errorf("retirement denied an unrelated gateway key: %v", err)
	}
	if err := Restore([]Key{stale, peer, marker}); err != nil {
		t.Fatal(err)
	}
	keys, err := Export()
	if err != nil || len(keys) != 2 || keys[0].ID != peer.ID || keys[1].ID != marker.ID {
		t.Errorf("restored store did not keep only the peer and retirement: %v", err)
	}
}

func TestAgentKeyLifecycleKeepsUserPolicy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	owner := strings.Repeat("a", 64)
	id := "agent-" + owner
	if _, undo, err := SetAgentKey(owner, "Devin Desktop", false); err != nil || undo != nil {
		t.Fatal("disabled binding created a key or a rollback", err)
	}
	secret, undo, err := SetAgentKey(owner, "Devin Desktop", true)
	if err != nil || secret == "" || undo == nil {
		t.Fatal("connected binding did not create a credential", err)
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if _, ok := Authenticate(secret); ok {
		t.Fatal("rolled-back key remains active")
	}
	secret, _, err = SetAgentKey(owner, "Devin Desktop", true)
	if err != nil {
		t.Fatal(err)
	}
	userKey, err := Update("add-key", Change{Name: "Devin Desktop"})
	if err != nil {
		t.Fatal(err)
	}
	models := []string{"fixture/allowed"}
	if _, err := Update("models-key", Change{Key: id, Models: models}); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"admin-key", "issuer-key", "memory-key", "access-key"} {
		if _, err := Update(action, Change{Key: id, Admin: AdminLocal, Issues: true, Memory: true, ReadOnly: true}); err == nil {
			t.Fatal("managed agent accepted a conflicting key authority", action)
		}
	}
	if _, _, err := SetAgentKey(owner, "Devin Desktop", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := Authenticate(secret); ok {
		t.Fatal("disconnected profile key remains active")
	}
	if _, ok := Authenticate(userKey); !ok {
		t.Fatal("disconnect revoked a separate key with the same name")
	}
	reconnected, undo, err := SetAgentKey(owner, "Devin Desktop", true)
	if err != nil || reconnected != secret || undo == nil {
		t.Fatal("reconnect did not reuse the managed credential", err)
	}
	who, ok := Authenticate(reconnected)
	if !ok || who.KeyID != id || !slices.Equal(who.Models, models) || who.MCPAllows("fixture", "read") {
		t.Fatal("reconnect changed the managed key policy")
	}
	if _, err := Update("rename-key", Change{Key: id, Name: "Edited during rollback"}); err != nil {
		t.Fatal(err)
	}
	if err := undo(); err == nil {
		t.Fatal("rollback replaced a concurrent user edit")
	}
	if who, ok := Authenticate(secret); !ok || who.KeyName != "Edited during rollback" {
		t.Fatal("rollback lost the user's current key")
	}
}

func TestRenewAgentKeyRetainsPolicyAndCanRollBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	owner := strings.Repeat("b", 64)
	old, _, err := SetAgentKey(owner, "Desktop", true)
	if err != nil {
		t.Fatal(err)
	}
	models := []string{"fixture/allowed"}
	if _, err := Update("models-key", Change{Key: "agent-" + owner, Models: models}); err != nil {
		t.Fatal(err)
	}
	before, err := Check(old)
	if err != nil {
		t.Fatal(err)
	}
	renewed, undo, err := RenewAgentKey(owner, "Desktop")
	if err != nil || renewed == old || undo == nil {
		t.Fatal("renewal did not replace the credential", err)
	}
	who, ok := Authenticate(renewed)
	if !ok || who.KeyID != before.KeyID || !slices.Equal(who.Models, models) {
		t.Fatal("renewal changed the binding or its model policy")
	}
	if _, ok := Authenticate(old); ok || Current(before) {
		t.Fatal("the prior connection still has authority")
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if _, ok := Authenticate(renewed); ok || !Current(before) {
		t.Fatal("rollback did not restore the original connection")
	}
}

func TestRetiredProfileCredentialsStayOutOfKeyOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	id := "agent-" + strings.Repeat("a", 64)
	old := "old-private-desktop-key"
	if err := Restore([]Key{{ID: id, Name: "Desktop", Secret: old}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("rotate-key", Change{Key: id, Secret: "new-private-desktop-key"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Update("add-key", Change{Name: "Separate key", Secret: old}); err == nil {
		t.Fatal("a retired credential was reissued")
	}
	if _, err := Update("add-key", Change{Name: "Separate key"}); err != nil {
		t.Fatal(err)
	}
	last := 1
	if _, err := Update("move-key", Change{Key: id, Index: &last}); err != nil {
		t.Fatal(err)
	}
	keys, err := List()
	if err != nil || len(keys) != 2 || keys[1].ID != id {
		t.Fatal("retirement record changed visible key order", err)
	}
	providerKeys, err := ProviderKeys("fixture", nil)
	if err != nil || len(providerKeys) != 2 {
		t.Errorf("provider editor listed a retirement record: %d entries, %v", len(providerKeys), err)
	}
	retired := retiredAgentKeyID(old)
	if err := SetProviderKeys("fixture", nil, []string{retired}, []string{"peer"}, nil); err == nil {
		t.Error("provider editor accepted a retirement record")
	}
	if err := ScopeBrowser(retired); err == nil {
		t.Error("browser scoping accepted a retirement record")
	}
}
