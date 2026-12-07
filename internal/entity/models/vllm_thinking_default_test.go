package models

import "testing"

// Chats default to Thinking=false; generic OpenAI-compatible endpoints (OVH
// Mistral) reject a "thinking" field, so only an explicit opt-in sends it.
func TestApplyVllmCompatibleThinkingSendsOnlyExplicitOptIn(t *testing.T) {
	off, on := false, true
	for _, tc := range []struct {
		name   string
		config *ChatConfig
		want   bool
	}{
		{"unset", nil, false},
		{"default off", &ChatConfig{Thinking: &off}, false},
		{"opt-in", &ChatConfig{Thinking: &on}, true},
	} {
		body := map[string]interface{}{"model": "Mistral-Small-3.2-24B-Instruct-2506"}
		applyVllmCompatibleThinking(body, "Mistral-Small-3.2-24B-Instruct-2506", tc.config)
		_, got := body["thinking"]
		if got != tc.want {
			t.Errorf("%s: thinking present=%v, want %v (%v)", tc.name, got, tc.want, body)
		}
	}
}
