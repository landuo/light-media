package mergesiteswitch

import (
	"context"
	"encoding/json"
	"testing"

	sdk "light-media/builtinplugins/internal/sdk"
)

type selectionSaveHost struct {
	installed []string
	current   map[string]json.RawMessage
	stored    map[string]json.RawMessage
	setValues map[string]json.RawMessage
}

func (h *selectionSaveHost) call(_ context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
	switch method {
	case sdk.BaseUpdateConfig:
		var input struct {
			Config map[string]json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal(raw, &input); err != nil {
			return nil, err
		}
		h.stored = input.Config
		return json.RawMessage(`true`), nil
	case switchCapability:
		var in request
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		switch in.Action {
		case "installed":
			if h.installed == nil {
				return json.RawMessage(`[]`), nil
			}
			return json.Marshal(h.installed)
		case "custom":
			return json.RawMessage(`[]`), nil
		case "get":
			if value, ok := h.current[in.Field]; ok {
				return value, nil
			}
			return json.RawMessage(`[]`), nil
		case "set":
			h.setValues[in.Field] = in.Value
			return json.RawMessage(`null`), nil
		}
	}
	// Logging and notification calls are irrelevant to this storage test.
	return json.RawMessage(`null`), nil
}

func sameRawJSON(a, b json.RawMessage) bool {
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	// The values in this test are arrays of numbers/booleans/strings.
	return string(mustJSON(left)) == string(mustJSON(right))
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestSaveSiteSelectionManualOverride(t *testing.T) {
	cases := []struct {
		name           string
		enable         string
		submitted      string
		oldTarget      string
		follow         bool
		wantFollow     bool
		wantStoredList string
		wantTarget     string
	}{
		{
			name:           "manual selection wins over enabled follow",
			enable:         `[1,2]`,
			submitted:      `[1]`,
			oldTarget:      `[1,2]`,
			follow:         true,
			wantFollow:     false,
			wantStoredList: `[1]`,
			wantTarget:     `[1]`,
		},
		{
			name:           "unchanged form list keeps enabled follow",
			enable:         `[1,2,3]`,
			submitted:      `[1,2]`,
			oldTarget:      `[1,2]`,
			follow:         true,
			wantFollow:     true,
			wantStoredList: `[1,2,3]`,
			wantTarget:     `[1,2,3]`,
		},
		{
			name:           "omitted list keeps enabled follow",
			enable:         `[1,2]`,
			submitted:      ``,
			oldTarget:      `[1,2,3]`,
			follow:         true,
			wantFollow:     true,
			wantStoredList: `[1,2]`,
			wantTarget:     `[1,2]`,
		},
		{
			name:           "disabled follow keeps submitted list",
			enable:         `[1,2,3]`,
			submitted:      `[1]`,
			oldTarget:      `[2]`,
			follow:         false,
			wantFollow:     false,
			wantStoredList: `[1]`,
			wantTarget:     `[1]`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := map[string]json.RawMessage{
				"enable_sites":               json.RawMessage(tc.enable),
				"signin_follow_enable_sites": json.RawMessage(jsonBool(tc.follow)),
			}
			if tc.submitted != "" {
				config["signin_sites"] = json.RawMessage(tc.submitted)
			}
			host := &selectionSaveHost{
				installed: []string{"AutoSignIn"},
				current:   map[string]json.RawMessage{"signin_sites": json.RawMessage(tc.oldTarget)},
				setValues: map[string]json.RawMessage{},
			}
			plugin := &Plugin{config: config}
			if err := plugin.save(context.Background(), host.call); err != nil {
				t.Fatal(err)
			}
			if host.stored == nil {
				t.Fatal("plugin configuration was not written")
			}
			if got := string(host.stored["signin_follow_enable_sites"]) == "true"; got != tc.wantFollow {
				t.Fatalf("follow = %v, want %v", got, tc.wantFollow)
			}
			if !sameRawJSON(host.stored["signin_sites"], json.RawMessage(tc.wantStoredList)) {
				t.Fatalf("stored signin_sites = %s, want %s", host.stored["signin_sites"], tc.wantStoredList)
			}
			if !sameRawJSON(host.setValues["signin_sites"], json.RawMessage(tc.wantTarget)) {
				t.Fatalf("peer signin_sites = %s, want %s", host.setValues["signin_sites"], tc.wantTarget)
			}
		})
	}
}

func jsonBool(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
