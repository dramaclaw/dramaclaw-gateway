package common

import "errors"

// ResolveMappedModelName follows channel aliases for both relay and model discovery.
func ResolveMappedModelName(mapping, name string) (string, error) {
	if mapping == "" || mapping == "{}" {
		return name, nil
	}
	var aliases map[string]string
	if err := UnmarshalJsonStr(mapping, &aliases); err != nil {
		return "", errors.New("unmarshal_model_mapping_failed")
	}
	seen := make(map[string]bool)
	for {
		next := aliases[name]
		if next == "" || next == name {
			return name, nil
		}
		if seen[name] {
			return "", errors.New("model_mapping_contains_cycle")
		}
		seen[name] = true
		name = next
	}
}
