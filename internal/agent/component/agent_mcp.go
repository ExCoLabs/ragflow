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

package component

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	einotool "github.com/cloudwego/eino/components/tool"
	"gorm.io/gorm"

	"ragflow/internal/agent/runtime"
	agenttool "ragflow/internal/agent/tool"
	"ragflow/internal/dao"
	mcpclient "ragflow/internal/mcp/client"
	"ragflow/internal/permission"
	servercfg "ragflow/internal/server"
	"ragflow/internal/storage"
)

// buildAgentMCPTools binds the saved tool selection to servers the canvas can use.
// Discovery happens when configuring the server; execution uses those schemas.
func buildAgentMCPTools(ctx context.Context, db *gorm.DB, raw any, timeout time.Duration) ([]einotool.BaseTool, error) {
	if raw == nil {
		return nil, nil
	}
	var selections []struct {
		ID    string                    `json:"mcp_id"`
		Tools map[string]mcpclient.Tool `json:"tools"`
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encode Agent MCP configuration: %w", err)
	}
	if err := json.Unmarshal(data, &selections); err != nil {
		return nil, fmt.Errorf("decode Agent MCP configuration: %w", err)
	}
	var tools []einotool.BaseTool
	toolIndex := 0
	for _, selection := range selections {
		if len(selection.Tools) == 0 {
			continue
		}
		state, err := runtime.GetStateFromContext(ctx)
		if err != nil || state == nil || db == nil {
			return nil, fmt.Errorf("MCP server %q: missing runtime tenant or database", selection.ID)
		}
		userID, _ := state.GetSysString("user_id")
		canvasID, _ := state.GetSysString("canvas_id")
		if strings.TrimSpace(userID) == "" || strings.TrimSpace(canvasID) == "" {
			return nil, fmt.Errorf("MCP server %q: missing runtime user or canvas", selection.ID)
		}
		tenantID, _ := state.GetSysString("tenant_id")
		tenantID = strings.TrimSpace(tenantID)
		contextUserID := permission.UserIDFromContext(ctx)
		contextTenantID := permission.TenantIDFromContext(ctx)
		if contextUserID != "" && contextUserID != userID {
			return nil, permission.ErrIdentityMismatch
		}
		if contextTenantID != "" && tenantID != "" && contextTenantID != tenantID {
			return nil, permission.ErrIdentityMismatch
		}
		if contextUserID == "" || contextTenantID == "" {
			ctx = permission.WithIdentity(ctx, userID, tenantID)
		}
		checker := permission.NewDatabaseChecker(db)
		err = checker.CheckDependencies(
			ctx,
			permission.ResourceRef{Kind: permission.ResourceKindCanvas, ID: canvasID},
			[]permission.ResourceRef{{Kind: permission.ResourceKindMCPServer, ID: selection.ID}},
			permission.OperationRun,
			permission.OperationUse,
		)
		if err != nil {
			return nil, fmt.Errorf("MCP server %q: authorize canvas dependency: %w", selection.ID, err)
		}
		server, err := dao.NewMCPServerDAO().GetByID(ctx, db, selection.ID)
		if err != nil {
			return nil, fmt.Errorf("load MCP server %q: %w", selection.ID, err)
		}
		if server == nil {
			return nil, fmt.Errorf("load MCP server %q: %w", selection.ID, permission.ErrResourceNotFound)
		}
		headers := make(map[string]string, len(server.Headers))
		for key, value := range server.Headers {
			s, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("MCP server %q: header %q must be a string", selection.ID, key)
			}
			headers[key] = s
		}
		variables := make(map[string]string, len(server.Variables))
		for key, value := range server.Variables {
			variables[key] = fmt.Sprint(value)
		}
		// Lets a server's header templates (e.g. ${sys_session_id}) tell the MCP
		// server which run and user a call belongs to; each call is its own MCP session.
		sessionID, _ := state.Sys["session_id"].(string)
		variables["sys_user_id"] = userID
		variables["sys_canvas_id"] = canvasID
		variables["sys_session_id"] = sessionID
		uploads, err := uploadsVariable(ctx, state, userID)
		if err != nil {
			return nil, fmt.Errorf("MCP server %q: %w", selection.ID, err)
		}
		variables["sys_uploads"] = uploads
		allowPrivateHosts := servercfg.MCPAllowPrivateHosts()
		for _, name := range slices.Sorted(maps.Keys(selection.Tools)) {
			descriptor := selection.Tools[name]
			descriptor.Name = name
			adapter := agenttool.NewMCPToolAdapterWithOptions(descriptor, mcpclient.CallOptions{
				URL: server.URL, ServerType: server.ServerType, Headers: headers, Variables: variables, Timeout: timeout,
				AllowPrivateHosts: allowPrivateHosts,
			})
			adapter.SetVisibleName(fmt.Sprintf("%s_%d", name, toolIndex))
			toolIndex++
			tools = append(tools, adapter)
		}
	}
	return tools, nil
}

// uploadLinkTTL outlives the longest agent run; the links die with it, not with the session.
const uploadLinkTTL = time.Hour

// uploadsVariable is ${sys_uploads}: base64url JSON [{name, size, url}] of this run's uploads
// (sys.uploads, set when Begin has upload_reference), empty when there are none. Base64 because
// file names are not header-safe.
func uploadsVariable(ctx context.Context, state *runtime.CanvasState, userID string) (string, error) {
	raw, _ := state.GetSys("uploads")
	var uploads []map[string]interface{}
	switch values := raw.(type) {
	case []map[string]interface{}:
		uploads = values
	case []any:
		for _, value := range values {
			if upload, ok := value.(map[string]interface{}); ok {
				uploads = append(uploads, upload)
			}
		}
	}
	if len(uploads) == 0 {
		return "", nil
	}
	store := storage.GetStorageFactory().GetStorage()
	if store == nil {
		return "", fmt.Errorf("storage not initialized")
	}
	links := make([]map[string]interface{}, 0, len(uploads))
	for _, upload := range uploads {
		id, _ := upload["id"].(string)
		name, _ := upload["name"].(string)
		createdBy, _ := upload["created_by"].(string)
		if id == "" || createdBy != userID {
			return "", fmt.Errorf("upload %q does not belong to the current user", name)
		}
		url, err := store.GetPresignedURL(ctx, createdBy+"-downloads", id, uploadLinkTTL)
		if err != nil {
			return "", fmt.Errorf("upload %q: presign: %w", name, err)
		}
		links = append(links, map[string]interface{}{"name": name, "size": upload["size"], "url": url})
	}
	encoded, err := json.Marshal(links)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}
