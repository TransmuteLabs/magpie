package extension

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUsage14FloorApplicabilityAndFreshness(t *testing.T) {
	manifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: 4}}}
	raw := json.RawMessage(`{"revision":"1","windows":[{"name":"ordinary","used":100,"notModels":["model-OffPeak"]},{"name":"mcp","unknown":true,"aside":true}]}`)
	_, fresh, err := ValidateUsageResult(manifest, raw)
	if err != nil || !fresh {
		t.Fatalf("ordinary fresh plus aside = %v %v", fresh, err)
	}
	manifest.Contract.Version.Minor = 3
	if _, _, err := ValidateUsageResult(manifest, raw); err == nil {
		t.Fatal("old contract silently accepted applicability")
	}
	manifest.Contract.Version.Minor = 4
	for _, raw := range []string{
		`{"revision":"01","windows":[]}`,
		`{"revision":null,"windows":[]}`,
		`{"revision":"","windows":[]}`,
		`{"windows":[{"name":"quota","used":20,"models":["a"],"notModels":["b"]}]}`,
		`{"windows":[{"name":"quota","used":20,"models":["A","a"]}]}`,
		`{"windows":[{"name":"quota","used":101}]}`,
		`{"windows":[{"name":"quota","used":1,"aside":null}]}`,
		`{"windows":[{"name":"quota","used":1,"asOf":-1}]}`,
		`{"asOf":null,"windows":[{"name":"quota","used":1}]}`,
		`{"windows":[{"name":"quota","used":1,"asOf":null}]}`,
		`{"windows":[{"name":"quota","used":1,"resetsAt":null}]}`,
		`null`,
	} {
		if _, _, err := ValidateUsageResult(manifest, json.RawMessage(raw)); err == nil {
			t.Error("invalid usage contract was accepted")
		}
	}
	for _, raw := range []string{
		`{"revision":"1","readDeferred":true,"windows":[{"name":"quota","used":0}]}`,
		`{"revision":"1","windows":[{"name":"quota","used":0,"asOf":1}]}`,
		`{"revision":"1","windows":[{"name":"quota","unknown":true}]}`,
	} {
		if _, fresh, err := ValidateUsageResult(manifest, json.RawMessage(raw)); err != nil || fresh {
			t.Fatalf("non-authoritative acknowledgment = %v %v", fresh, err)
		}
	}
}

func TestUsageTimestampRange(t *testing.T) {
	manifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: 4}}}
	const lastMillisecond = 253402300799999
	for _, field := range []struct {
		name string
		set  func(*UsageResult, int64)
	}{
		{"result asOf", func(result *UsageResult, value int64) { result.AsOf = value }},
		{"window asOf", func(result *UsageResult, value int64) { result.Windows[0].AsOf = value }},
		{"window resetsAt", func(result *UsageResult, value int64) { result.Windows[0].ResetsAt = value }},
	} {
		t.Run(field.name, func(t *testing.T) {
			for _, value := range []int64{-1, 0, lastMillisecond, lastMillisecond + 1} {
				result := UsageResult{Windows: []UsageWindow{{Name: "quota", Used: 12}}}
				field.set(&result, value)
				raw, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				_, fresh, err := ValidateUsageResult(manifest, raw)
				inRange := value >= 0 && value <= lastMillisecond
				if (err == nil) != inRange || !inRange && fresh {
					t.Errorf("timestamp %d: fresh=%v err=%v, want valid=%v", value, fresh, err, inRange)
				}
			}
		})
	}
}

func TestUsage21StateCASValidation(t *testing.T) {
	manifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: UsageStateCASAPIMinor}}}
	valid := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"quota.paid-downshift","version":"0","value":{"day":"2026-11-27","regular_models":["m1"]}}}`)
	result, fresh, err := ValidateUsageResult(manifest, valid)
	if err != nil || !fresh || result.StateCAS == nil || result.StateCAS.Key != "quota.paid-downshift" {
		t.Fatalf("valid fresh stateCas = %+v fresh=%v err=%v", result.StateCAS, fresh, err)
	}
	for _, minor := range []int{3, 4, 12, 20} {
		oldManifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: minor}}}
		if _, _, err := ValidateUsageResult(oldManifest, valid); err == nil {
			t.Fatalf("contract 1.%d accepted usage stateCas", minor)
		}
	}
	oversize := `{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","version":"0","value":"` + strings.Repeat("x", 1<<20) + `"}}`
	for _, raw := range []string{
		`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":null}`,
		`{"revision":"1","readDeferred":true,"windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","value":{}}}`,
		`{"revision":"1","error":"failed","windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","value":{}}}`,
		`{"revision":"1","asOf":1,"windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","value":{}}}`,
		`{"revision":"1","windows":[{"name":"quota","unknown":true}],"stateCas":{"key":"k","value":{}}}`,
		`{"revision":"1","windows":[],"stateCas":{"key":"k","value":{}}}`,
		`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"","value":{}}}`,
		`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","version":"01","value":{}}}`,
		`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"k","version":"abc","value":{}}}`,
		`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"k"}}`,
		oversize,
	} {
		if _, _, err := ValidateUsageResult(manifest, json.RawMessage(raw)); err == nil {
			t.Errorf("invalid usage stateCas was accepted: %s", raw[:min(len(raw), 120)])
		}
	}
}

func TestUsage21CompatibilityBoundary(t *testing.T) {
	// Control 1: Old host (1.20) + New SDK (1.21, ^1.21) is rejected at admission before dispatch.
	oldHost := FullContract()
	oldHost.Version = APIVersion{Major: 1, Minor: 20}
	newSDK := testManifest(AccountAuth, OutboundExecutor, UsageReporter)
	newSDK.Providers = []ProviderDescriptor{providerDescriptor()}
	newSDK.Contract.Version = APIVersion{Major: 1, Minor: UsageStateCASAPIMinor}
	newSDK.Compatibility = &Compatibility{HostAPI: "^1.21"}
	if err := CheckCompatibility(newSDK); err != nil {
		t.Fatalf("new host refused valid 1.21 SDK manifest: %v", err)
	}
	if err := oldHost.Check(newSDK.Contract); err == nil {
		t.Fatal("old 1.20 host admitted 1.21 SDK manifest instead of rejecting before dispatch")
	}

	// Control 2: New host (1.21) + Old SDK (1.12, ^1.12) is admitted and works identically without stateCas.
	oldSDK := testManifest(AccountAuth, OutboundExecutor, UsageReporter)
	oldSDK.Providers = []ProviderDescriptor{providerDescriptor()}
	oldSDK.Contract.Version = APIVersion{Major: 1, Minor: 12}
	oldSDK.Compatibility = &Compatibility{HostAPI: "^1.12"}
	if err := CheckCompatibility(oldSDK); err != nil {
		t.Fatalf("new 1.21 host refused existing 1.12 SDK manifest: %v", err)
	}
	ordinary := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":20}]}`)
	if _, fresh, err := ValidateUsageResult(oldSDK, ordinary); err != nil || !fresh {
		t.Fatalf("new host rejected ordinary usage from 1.12 SDK: fresh=%v err=%v", fresh, err)
	}
	withCAS := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"quota.paid-downshift","version":"0","value":{"day":"2026-11-27","regular_models":["m1"]}}}`)
	if _, _, err := ValidateUsageResult(oldSDK, withCAS); err == nil {
		t.Fatal("new host accepted stateCas from unnegotiated 1.12 SDK")
	}
}

func TestUsage22StateCheckValidation(t *testing.T) {
	manifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: UsageStateCheckAPIMinor}}}
	for _, version := range []string{"0", "2"} {
		raw, err := json.Marshal(UsageResult{
			Revision:   "1",
			Windows:    []UsageWindow{{Name: "quota", Used: 20}},
			StateCheck: &StateVersionCheck{Key: "quota.paid-downshift", Version: version},
		})
		if err != nil {
			t.Fatalf("marshal stateCheck version %q: %v", version, err)
		}
		result, fresh, err := ValidateUsageResult(manifest, raw)
		if err != nil || !fresh || result.StateCheck == nil ||
			result.StateCheck.Key != "quota.paid-downshift" || result.StateCheck.Version != version {
			t.Fatalf("valid fresh stateCheck version %q = %+v fresh=%v err=%v", version, result.StateCheck, fresh, err)
		}
	}

	for _, raw := range []string{
		`{"revision":"1","asOf":1,"windows":[{"name":"quota","used":20}],"stateCheck":{"key":"quota.paid-downshift","version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20,"asOf":1}],"stateCheck":{"key":"quota.paid-downshift","version":"1"}}`,
		`{"revision":"1","windows":[{"name":"quota","unknown":true}],"stateCheck":{"key":"quota.paid-downshift","version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20},{"name":"benefit","unknown":true}],"stateCheck":{"key":"quota.paid-downshift","version":"2"}}`,
		`{"revision":"1","windows":[{"name":"quota","error":"partial"}],"stateCheck":{"key":"quota.paid-downshift","version":"1"}}`,
		`{"revision":"1","windows":[],"stateCheck":{"key":"quota.paid-downshift","version":"0"}}`,
	} {
		result, fresh, err := ValidateUsageResult(manifest, json.RawMessage(raw))
		if err != nil || fresh || result.StateCheck == nil || result.StateCheck.Key != "quota.paid-downshift" {
			t.Errorf("partial usage stateCheck was rejected: %+v fresh=%v err=%v raw=%s", result.StateCheck, fresh, err, raw)
		}
	}

	valid := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"quota.paid-downshift","version":"0"}}`)
	for _, minor := range []int{3, 4, 12, 20, 21} {
		oldManifest := Manifest{Contract: Contract{Version: APIVersion{Major: 1, Minor: minor}}}
		if _, _, err := ValidateUsageResult(oldManifest, valid); err == nil {
			t.Fatalf("contract 1.%d accepted usage stateCheck", minor)
		}
	}

	for _, raw := range []string{
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":null}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCas":{"key":"k","version":"0","value":{}},"stateCheck":{"key":"k","version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCas":null,"stateCheck":{"key":"k","version":"0"}}`,
		`{"revision":"1","readDeferred":true,"windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":"0"}}`,
		`{"revision":"1","error":"failed","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"","version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"version":"0"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":""}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":null}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":"01"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":"-1"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":"abc"}}`,
		`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"k","version":" 1"}}`,
	} {
		if _, _, err := ValidateUsageResult(manifest, json.RawMessage(raw)); err == nil {
			t.Errorf("invalid usage stateCheck was accepted: %s", raw)
		}
	}
}

func TestUsage22CompatibilityBoundary(t *testing.T) {
	// Control 1: Old host (1.21) + New SDK (1.22, ^1.22) is rejected at admission before dispatch.
	oldHost := FullContract()
	oldHost.Version = APIVersion{Major: 1, Minor: UsageStateCASAPIMinor}
	newSDK := testManifest(AccountAuth, OutboundExecutor, UsageReporter)
	newSDK.Providers = []ProviderDescriptor{providerDescriptor()}
	newSDK.Contract.Version = APIVersion{Major: 1, Minor: UsageStateCheckAPIMinor}
	newSDK.Compatibility = &Compatibility{HostAPI: "^1.22"}
	if err := CheckCompatibility(newSDK); err != nil {
		t.Fatalf("new host refused valid 1.22 SDK manifest: %v", err)
	}
	if err := oldHost.Check(newSDK.Contract); err == nil {
		t.Fatal("old 1.21 host admitted 1.22 SDK manifest instead of rejecting before dispatch")
	}

	// Control 2: New host (1.22) + Old SDK (1.21, ^1.21) is admitted, accepts stateCas, and rejects stateCheck.
	oldSDK := testManifest(AccountAuth, OutboundExecutor, UsageReporter)
	oldSDK.Providers = []ProviderDescriptor{providerDescriptor()}
	oldSDK.Contract.Version = APIVersion{Major: 1, Minor: UsageStateCASAPIMinor}
	oldSDK.Compatibility = &Compatibility{HostAPI: "^1.21"}
	if err := CheckCompatibility(oldSDK); err != nil {
		t.Fatalf("new 1.22 host refused existing 1.21 SDK manifest: %v", err)
	}
	ordinary := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":20}]}`)
	if _, fresh, err := ValidateUsageResult(oldSDK, ordinary); err != nil || !fresh {
		t.Fatalf("new host rejected ordinary usage from 1.21 SDK: fresh=%v err=%v", fresh, err)
	}
	withCAS := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":100}],"stateCas":{"key":"quota.paid-downshift","version":"0","value":{"day":"2026-11-27","regular_models":["m1"]}}}`)
	if _, fresh, err := ValidateUsageResult(oldSDK, withCAS); err != nil || !fresh {
		t.Fatalf("new host rejected stateCas from 1.21 SDK: fresh=%v err=%v", fresh, err)
	}
	withCheck := json.RawMessage(`{"revision":"1","windows":[{"name":"quota","used":20}],"stateCheck":{"key":"quota.paid-downshift","version":"0"}}`)
	if _, _, err := ValidateUsageResult(oldSDK, withCheck); err == nil {
		t.Fatal("new host accepted stateCheck from unnegotiated 1.21 SDK")
	}
}
