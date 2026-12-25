package testkit

import (
	"encoding/json"
	"fmt"
	"os"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/installation/registry"
)

// FixtureInstallation resolves the fixture's registered launcher while retaining
// its admission. The facade verifies authority; fixtures carry no runtime inventory.
func FixtureInstallation[A any](admission A) (A, vcs.RuntimeFiles, error) {
	data, err := json.Marshal(admission)
	if err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	var registryPath, recordID string
	if err := json.Unmarshal(fields["registryPath"], &registryPath); err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	if err := json.Unmarshal(fields["installedTargetIdentity"], &recordID); err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	data, err = os.ReadFile(registryPath)
	if err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	var registry struct{ Records []registry.RegistryRecord }
	if err := json.Unmarshal(data, &registry); err != nil {
		return admission, vcs.RuntimeFiles{}, err
	}
	for _, record := range registry.Records {
		if record.ID == recordID {
			fields["launcherPath"], _ = json.Marshal(record.LauncherPath)
			data, err = json.Marshal(fields)
			if err == nil {
				err = json.Unmarshal(data, &admission)
			}
			return admission, vcs.RuntimeFiles{}, err
		}
	}
	return admission, vcs.RuntimeFiles{}, fmt.Errorf("fixture installation %s is missing", recordID)
}
