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

package handler

import (
	"ragflow/internal/common"

	"github.com/gin-gonic/gin"
)

// GitHubAuthCallback serves the static /auth/oauth/github/callback route,
// which shadows the generic one for a channel named "github".
func (h *UserHandler) GitHubAuthCallback(c *gin.Context) {
	h.oauthCallback(c, "github")
}

// OAuthLogin starts an SSO login through a channel of the `oauth:` config.
func (h *UserHandler) OAuthLogin(c *gin.Context) {
	h.oauthLogin(c, c.Param("channel"))
}

// OAuthChannelCallback completes an SSO login started by OAuthLogin.
func (h *UserHandler) OAuthChannelCallback(c *gin.Context) {
	h.oauthCallback(c, c.Param("channel"))
}

// GetLoginChannels lists the configured SSO login channels.
func (h *UserHandler) GetLoginChannels(c *gin.Context) {
	channels, code, err := h.userService.GetLoginChannels()
	if err != nil {
		common.Respond(c, 0, code, []interface{}{}, "Load channels failure, error: "+err.Error())
		return
	}
	common.RespondSuccess(c, channels, "success")
}
