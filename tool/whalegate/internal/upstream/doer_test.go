package upstream

import "testing"

func TestJoinURLDoesNotDuplicateVersion(t *testing.T) {
	cases := []struct{ base, path, want string }{
		{"https://api.openai.com", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1/", "v1/messages", "https://api.openai.com/v1/messages"},
		{"https://text.pollinations.ai", "/openai", "https://text.pollinations.ai/openai"},
		{"https://example.com/api", "/v1/models", "https://example.com/api/v1/models"},
		{"https://example.com/v2", "/v1/models", "https://example.com/v2/v1/models"},
	}
	for _, tc := range cases {
		if got := joinURL(tc.base, tc.path); got != tc.want {
			t.Errorf("joinURL(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}
