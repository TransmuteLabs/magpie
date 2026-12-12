package agent

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
)

// Discovery reads one complete stash snapshot. Taking the writer lock
// here would create stash.json.lock even for an inactive profile.
func extensionLegacyAgentOwner(plugin, id string) (string, error) {
	info, err := os.Lstat(stashPath())
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > extensionBindingLimit {
		return "", errors.New("previous agent ownership is unreadable")
	}
	file, err := os.Open(stashPath())
	if err != nil {
		return "", err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Size() > extensionBindingLimit {
		return "", errors.New("previous agent ownership changed during read")
	}
	values := map[string]string{}
	decoder := json.NewDecoder(io.LimitReader(file, extensionBindingLimit+1))
	if decoder.Decode(&values) != nil || values == nil || decoder.Decode(new(any)) != io.EOF {
		return "", errors.New("previous agent ownership is invalid")
	}
	return values["sdk.agent."+plugin+":"+id], nil
}
