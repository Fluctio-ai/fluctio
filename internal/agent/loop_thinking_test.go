package agent

import "testing"

// TestPopThinkingOff pins the per-send thinking toggle's wire contract:
// the key is always REMOVED from params (it must never leak into the
// LLM-facing Client Parameters blob), thinking defaults ON (a missing
// key or an explicit truthy value = leave the provider alone), and only
// an explicit falsy value suppresses reasoning for the turn.
func TestPopThinkingOff(t *testing.T) {
	cases := []struct {
		name   string
		params map[string]any
		want   bool
	}{
		{"nil params", nil, false},
		{"missing key defaults on", map[string]any{}, false},
		{"explicit false turns off", map[string]any{"thinking": false}, true},
		{"explicit true stays on", map[string]any{"thinking": true}, false},
		{"string false turns off", map[string]any{"thinking": "false"}, true},
		{"zero number turns off", map[string]any{"thinking": float64(0)}, true},
		{"string true stays on", map[string]any{"thinking": "true"}, false},
		{"unrelated keys untouched", map[string]any{"chatOnly": true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := popThinkingOff(tc.params); got != tc.want {
				t.Errorf("popThinkingOff(%v) = %v, want %v", tc.params, got, tc.want)
			}
			if _, leaked := tc.params["thinking"]; leaked {
				t.Errorf("thinking key must be removed from params, got %v", tc.params)
			}
		})
	}
}
