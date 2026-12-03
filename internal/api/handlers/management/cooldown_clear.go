package management

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type cooldownClearRequest struct {
	AuthIndex string `json:"auth_index"`
	All       bool   `json:"all"`
}

type cooldownClearResponse struct {
	Status      string                    `json:"status"`
	Credentials []cooldownClearCredential `json:"credentials"`
}

type cooldownClearCredential struct {
	AuthIndex string   `json:"auth_index"`
	Name      string   `json:"name,omitempty"`
	Provider  string   `json:"provider"`
	Models    []string `json:"models"`
	// QuotaRefresh is recorded, failed, or skipped for the usage read made after the clear
	QuotaRefresh coreauth.QuotaRefresh `json:"quota_refresh"`
}

// ClearCooldowns clears cached rate-limit state, meaning cooldowns, quota readings and
// usage-read backoff, for one credential (auth_index) or every credential (all), then reads
// their usage again before responding
func (h *Handler) ClearCooldowns(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	var req cooldownClearRequest
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(errBind, http.StatusBadRequest), gin.H{"error": "invalid request body"})
		return
	}
	authIndex := strings.TrimSpace(req.AuthIndex)
	if (authIndex != "") == req.All {
		c.JSON(http.StatusBadRequest, gin.H{"error": "set either auth_index or all"})
		return
	}
	var ids []string
	if req.All {
		for _, auth := range h.authManager.List() {
			if auth != nil {
				ids = append(ids, auth.ID)
			}
		}
	} else {
		auth := h.authByIndex(authIndex)
		if auth == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
			return
		}
		ids = []string{auth.ID}
	}
	cleared, errClear := h.authManager.ClearCooldowns(c.Request.Context(), ids)
	if errClear != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to clear cooldowns: " + errClear.Error()})
		return
	}
	if !req.All && len(cleared) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "auth not found"})
		return
	}
	resp := cooldownClearResponse{Status: "ok", Credentials: make([]cooldownClearCredential, 0, len(cleared))}
	for _, result := range cleared {
		result.Auth.EnsureIndex()
		models := result.Models
		if models == nil {
			models = []string{}
		}
		resp.Credentials = append(resp.Credentials, cooldownClearCredential{
			AuthIndex:    result.Auth.Index,
			Name:         result.Auth.FileName,
			Provider:     result.Auth.Provider,
			Models:       models,
			QuotaRefresh: result.Quota,
		})
	}
	c.JSON(http.StatusOK, resp)
}
