//
//  Copyright 2026 The InfiniFlow Authors. All Rights Reserved.
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.
//

// Package tool — MCP (Model Context Protocol) wrapper.
//
// Wraps a single MCP-server-discovered tool (mcpclient.Tool) as
// an eino BaseTool so it can be invoked from inside the Agent's
// ReAct loop. Discovery and invocation use the MCP client
// (ragflow/internal/mcp/client).
package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ragflow/internal/agent/runtime"
	mcpclient "ragflow/internal/mcp/client"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

// MCPToolAdapter wraps a single MCP-discovered tool descriptor as an
// eino InvokableTool. The wire format matches what eino's react.Agent
// expects: a ToolInfo with name/description/params, and an
// InvokableRun that accepts a JSON arguments string and returns a
// string result.
//
// InvokableRun dispatches through mcpclient.CallTool
// (streamable-HTTP transport). The MCP server URL + headers
// are captured on construction so the adapter has everything it
// needs to call back into the server. Adapters built without
// a URL (legacy callers) fall back to the "not yet wired"
// sentinel so existing call sites don't break.
type MCPToolAdapter struct {
	mcpTool           mcpclient.Tool
	visibleName       string
	serverType        string
	variables         map[string]string
	serverURL         string
	headers           map[string]string
	timeout           time.Duration
	httpClient        *http.Client
	allowPrivateHosts bool
}

// NewMCPToolAdapter constructs a wrapper for a single MCP tool.
// The returned adapter has no MCP server URL and so cannot be
// invoked — use NewMCPToolAdapterWithServer for adapters that
// need to call back into the server.
func NewMCPToolAdapter(t mcpclient.Tool) *MCPToolAdapter {
	return &MCPToolAdapter{mcpTool: t}
}

// NewMCPToolAdapterWithServer constructs a wrapper that knows
// the MCP server URL + transport headers. InvokableRun uses this
// to route InvokableRun into mcpclient.CallTool.
func NewMCPToolAdapterWithServer(t mcpclient.Tool, serverURL string, headers map[string]string, timeout time.Duration) *MCPToolAdapter {
	return &MCPToolAdapter{
		mcpTool:   t,
		serverURL: serverURL,
		headers:   headers,
		timeout:   timeout,
	}
}

// NewMCPToolAdapterFull is the most-configurable constructor;
// callers can also pass an *http.Client (e.g. an httptest server's
// Client, or a custom transport with mTLS) so the underlying
// CallTool call doesn't have to fall back to a pinned client.
func NewMCPToolAdapterFull(t mcpclient.Tool, serverURL string, headers map[string]string, timeout time.Duration, client *http.Client) *MCPToolAdapter {
	return &MCPToolAdapter{
		mcpTool:    t,
		serverURL:  serverURL,
		headers:    headers,
		timeout:    timeout,
		httpClient: client,
	}
}

// NewMCPToolAdapterWithOptions preserves the server transport and header variables.
func NewMCPToolAdapterWithOptions(t mcpclient.Tool, opts mcpclient.CallOptions) *MCPToolAdapter {
	return &MCPToolAdapter{mcpTool: t, serverURL: opts.URL, serverType: opts.ServerType, headers: opts.Headers, variables: opts.Variables, timeout: opts.Timeout, httpClient: opts.HTTPClient, allowPrivateHosts: opts.AllowPrivateHosts}
}

// Name returns the underlying MCP tool name.
func (m *MCPToolAdapter) Name() string {
	if m.visibleName != "" {
		return m.visibleName
	}
	return m.mcpTool.Name
}

// Info returns eino-compatible tool metadata. The MCP client stores the
// full inputSchema object ({"type":"object","properties":{...},"required":
// [...]}) on mcpTool.InputSchema, so we pass it through to eino's
// JSON Schema channel untouched. That keeps the real parameter names under
// "properties" (never the schema's top-level keys like "type"/"properties"/
// "required") together with each property's type/description/required flag
// and any richer keywords (enum, default, items, nested objects, anyOf/oneOf,
// ...). A tool with no inputSchema takes no parameters: ParamsOneOf is left
// nil so callers emit an empty object schema instead of an invalid schema.
func (m *MCPToolAdapter) Info(_ context.Context) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{
		Name: m.Name(),
		Desc: m.mcpTool.Description,
	}
	if len(m.mcpTool.InputSchema) == 0 {
		return info, nil
	}
	var js jsonschema.Schema
	raw, err := json.Marshal(m.mcpTool.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("encode MCP tool %q inputSchema: %w", m.mcpTool.Name, err)
	}
	if err := json.Unmarshal(raw, &js); err != nil {
		return nil, fmt.Errorf("parse MCP tool %q inputSchema: %w", m.mcpTool.Name, err)
	}
	info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	return info, nil
}

// InvokableRun is the eino entry point. When the adapter was
// built with a server URL, dispatch through mcpclient.CallTool.
// Legacy adapters (no URL) keep the "not yet wired" sentinel
// so existing tests that pin the error message don't break.
func (m *MCPToolAdapter) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	if m.serverURL == "" {
		return "", fmt.Errorf("mcp tool %q: tools/call not yet implemented in mcpclient; arguments were: %s",
			m.mcpTool.Name, argumentsInJSON)
	}
	argsJSON, mErr := marshalArguments(argumentsInJSON)
	if mErr != nil {
		return "", mErr
	}
	argsJSON, mErr = authorizeScopedMCP(ctx, m.mcpTool.Name, argsJSON)
	if mErr != nil {
		var argErr *scopeArgError
		if errors.As(mErr, &argErr) {
			// The model supplied document arguments the scope rejects;
			// answer as tool output so it can correct the call instead
			// of failing the whole run.
			return "scope error: " + argErr.Error(), nil
		}
		return "", mErr
	}
	res, err := mcpclient.CallTool(ctx, mcpclient.CallOptions{
		URL:               m.serverURL,
		ServerType:        m.serverType,
		Variables:         withRequestScope(ctx, m.variables),
		Headers:           m.headers,
		ToolName:          m.mcpTool.Name,
		Arguments:         argsJSON,
		Timeout:           m.timeout,
		HTTPClient:        m.httpClient,
		AllowPrivateHosts: m.allowPrivateHosts,
	})
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", nil
	}
	if res.IsError {
		// Surface the structured tool error under a known prefix
		// so the ReAct loop can route it as a tool-level error
		// rather than a transport failure.
		return "", &MCPToolError{Tool: m.mcpTool.Name, Text: res.Text}
	}
	recordMCPDocumentReferences(ctx, m.mcpTool.Name, res.Text)
	return res.Text, nil
}

// withRequestScope adds this turn's scope as ${sys_request_scope}; the
// adapter's variables are shared by every turn, so they are copied.
func withRequestScope(ctx context.Context, vars map[string]string) map[string]string {
	out := make(map[string]string, len(vars)+1)
	for k, v := range vars {
		out[k] = v
	}
	out["sys_request_scope"] = runtime.RequestScopeFromContext(ctx).HeaderValue()
	return out
}

// MCPToolError is a tool-level failure the MCP server reported itself
// (isError), as opposed to a transport or protocol failure. An Agent with
// tool_errors_to_model hands its text to the model instead of failing the run.
type MCPToolError struct {
	Tool string
	Text string
}

func (e *MCPToolError) Error() string {
	return fmt.Sprintf("mcp tool %q returned isError: %s", e.Tool, e.Text)
}

func recordMCPDocumentReferences(ctx context.Context, toolName, text string) {
	if toolName != "document_search" && toolName != "document_read" {
		return
	}
	state, err := runtime.GetStateFromContext(ctx)
	if err != nil || state == nil {
		return
	}
	var result struct {
		Reference struct {
			Chunks []struct {
				ChunkID      string `json:"chunk_id"`
				Content      string `json:"content"`
				DocumentID   string `json:"document_id"`
				DocumentName string `json:"document_name"`
				DatasetID    string `json:"dataset_id"`
			} `json:"chunks"`
		} `json:"reference"`
	}
	if json.Unmarshal([]byte(text), &result) != nil {
		return
	}
	chunks := make([]RetrievalChunk, 0, len(result.Reference.Chunks))
	for _, c := range result.Reference.Chunks {
		if strings.TrimSpace(c.ChunkID) == "" || strings.TrimSpace(c.Content) == "" ||
			strings.TrimSpace(c.DocumentID) == "" || strings.TrimSpace(c.DocumentName) == "" || strings.TrimSpace(c.DatasetID) == "" {
			continue
		}
		chunks = append(chunks, RetrievalChunk{
			ID: c.ChunkID, Content: c.Content, DocumentID: c.DocumentID,
			DocumentName: c.DocumentName, DatasetID: c.DatasetID,
		})
	}
	if len(chunks) > 0 {
		state.SetRetrievalReferences(referenceChunksFromRetrieval(chunks), referenceDocAggsFromRetrieval(chunks))
	}
}

// Close releases resources held by the adapter. In Go's architecture
// MCP sessions are per-invocation (created and torn down within each
// InvokableRun call), so there are no persistent connections to drain.
// The primary resource is the http.Client's idle-connection pool;
// calling Close explicitly drops those idle connections so they don't
// accumulate across many adapter instances over long-running processes.
// Mirrors Python's close_sync() in common/mcp_tool_call_conn.py.
func (m *MCPToolAdapter) Close() {
	if m.httpClient != nil {
		m.httpClient.CloseIdleConnections()
	}
}

// BuildMCPToolAdapters wraps a slice of mcpclient.Tool descriptors as
// eino InvokableTool. Returned slice is suitable for handing to
// agenttool.NewRetrieverTool / NewMCPToolAdapter paths or directly to
// the Agent's tool list.
func BuildMCPToolAdapters(tools []mcpclient.Tool) []tool.InvokableTool {
	out := make([]tool.InvokableTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, NewMCPToolAdapter(t))
	}
	return out
}

// marshalArguments is a helper for the future tools/call
// implementation. The argumentsInJSON string from eino is
// round-tripped through json.RawMessage before being passed to the
// MCP server so the server's expected payload structure is preserved.
func marshalArguments(argumentsInJSON string) (json.RawMessage, error) {
	if argumentsInJSON == "" || argumentsInJSON == "{}" {
		return json.RawMessage("{}"), nil
	}
	if !json.Valid([]byte(argumentsInJSON)) {
		return nil, fmt.Errorf("mcp tool: arguments are not valid JSON: %q", argumentsInJSON)
	}
	return json.RawMessage(argumentsInJSON), nil
}

// SetVisibleName disambiguates the model-facing name while retaining wire name.
func (m *MCPToolAdapter) SetVisibleName(name string) { m.visibleName = name }
