package main

import (
	"encoding/json"
	"io"
)

// decodeTestAndroidInputs reads either the single-event object or the batched
// {"events":[...]} format used by the Android input API.
func decodeTestAndroidInputs(r io.Reader) ([]AndroidInput, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	if ev, ok := probe["events"]; ok {
		var events []AndroidInput
		if err := json.Unmarshal(ev, &events); err != nil {
			return nil, err
		}
		return events, nil
	}
	var in AndroidInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	return []AndroidInput{in}, nil
}
