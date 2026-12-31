package server

import (
	"encoding/json"
	"net/http"

	"workbuddy2api/internal/auth"
)

// handleAccountProxy 设置或清空单个账号的独立出站代理（http/https/socks5），立即生效并持久化至账号凭证文件。
func (h *Handler) handleAccountProxy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UID   string `json:"uid"`
		Proxy string `json:"proxy"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数错误：缺少 uid"})
		return
	}

	cleaned, err := auth.ValidateProxyURL(req.Proxy)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	user := h.getWebSessionUser(r)
	a := h.cfg.Pool.AuthByUID(req.UID)
	if a == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "未找到该账号"})
		return
	}
	if !h.isAccountOwnedBy(a, user) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "权限不足：只能修改自己名下账号的代理"})
		return
	}

	a.SetProxy(cleaned)
	if a.FilePath != "" {
		if err := a.SaveAtomic(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存代理配置失败: " + err.Error()})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"uid":       req.UID,
		"has_proxy": cleaned != "",
		"proxy":     auth.MaskProxy(cleaned),
	})
}
