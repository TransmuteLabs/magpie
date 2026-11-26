package extension

import (
	"encoding/json"
	"fmt"
)

const (
	FinalRetrySettingsCapability Capability = "final-retry-settings"
	FinalRetryCountSetting                  = "maxSameAccountRetries"
	FinalRetryWaitSetting                   = "maxRetryWaitMs"
)

type FinalRetrySettings struct {
	Count  int
	WaitMS int
}

func (manifest Manifest) validateFinalRetrySettings() error {
	if !manifest.Contract.Has(FinalRetrySettingsCapability) {
		return nil
	}
	if !manifest.Contract.Has(RequestPolicy) || !manifest.Contract.Has(OutboundExecutor) {
		return fmt.Errorf("final retry settings require request policy and an outbound executor")
	}
	wanted := map[string]float64{FinalRetryCountSetting: 64, FinalRetryWaitSetting: 300000}
	for _, setting := range manifest.Settings {
		maximum, ok := wanted[setting.Name]
		if !ok {
			continue
		}
		normalized, err := setting.Normalize()
		if err != nil || setting.Kind != FeatureSettingInteger || normalized.Default != int64(-1) ||
			setting.Minimum == nil || *setting.Minimum != -1 || setting.Maximum == nil || *setting.Maximum != maximum {
			return fmt.Errorf("invalid final retry setting %q", setting.Name)
		}
		delete(wanted, setting.Name)
	}
	if len(wanted) != 0 {
		return fmt.Errorf("final retry settings require %s and %s", FinalRetryCountSetting, FinalRetryWaitSetting)
	}
	return nil
}

func ReadFinalRetrySettings(config json.RawMessage) (FinalRetrySettings, error) {
	limits := FinalRetrySettings{Count: -1, WaitMS: -1}
	var values map[string]json.RawMessage
	if json.Unmarshal(config, &values) != nil || values == nil {
		return limits, fmt.Errorf("final retry settings require a JSON object")
	}
	for _, field := range []struct {
		name    string
		maximum float64
		target  *int
	}{
		{FinalRetryCountSetting, 64, &limits.Count},
		{FinalRetryWaitSetting, 300000, &limits.WaitMS},
	} {
		raw, present := values[field.name]
		if !present {
			continue
		}
		var value *float64
		if json.Unmarshal(raw, &value) != nil || value == nil || *value < -1 || *value > field.maximum || float64(int(*value)) != *value {
			return limits, fmt.Errorf("invalid final retry setting %q", field.name)
		}
		*field.target = int(*value)
	}
	return limits, nil
}
