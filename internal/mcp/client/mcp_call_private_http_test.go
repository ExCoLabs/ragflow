package mcpclient

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Internal MCP servers (compose network, private address) the operator opted
// into receive their credential header over http; without the opt-in they do not.
func TestCallToolSendsCredentialsOverHTTPOnlyToOptedInPrivateHosts(t *testing.T) {
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		http.Error(w, "not an MCP server", http.StatusTeapot)
	}))
	defer srv.Close()

	opts := CallOptions{URL: srv.URL + "/mcp", ServerType: "streamable-http", ToolName: "t",
		Headers: map[string]string{"Authorization": "Bearer secret"}, Timeout: 2 * time.Second, AllowPrivateHosts: true}
	_, err := CallTool(t.Context(), opts)
	if err != nil && strings.Contains(err.Error(), "cleartext") {
		t.Fatalf("opted-in private host refused: %v", err)
	}
	if v, _ := gotAuth.Load().(string); v != "Bearer secret" {
		t.Fatalf("server saw Authorization %q, want the configured header", v)
	}

	opts.AllowPrivateHosts = false
	if _, err := CallTool(t.Context(), opts); err == nil {
		t.Fatal("private host without opt-in must be refused")
	}
}

func TestIsPrivateAddress(t *testing.T) {
	for ip, want := range map[string]bool{"172.18.0.5": true, "10.0.0.1": true, "127.0.0.1": true, "8.8.8.8": false, "": false} {
		if got := isPrivateAddress(ip); got != want {
			t.Errorf("isPrivateAddress(%q) = %v, want %v", ip, got, want)
		}
	}
}
