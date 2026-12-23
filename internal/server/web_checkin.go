package server

import (
	"net/http"
	"time"

	"workbuddy2api/internal/pool"
)

func (h *Handler) handleCheckinHistory(w http.ResponseWriter, r *http.Request) {
	user := h.getWebSessionUser(r)
	cst := time.FixedZone("CST", 8*3600)
	type todayAccountItem struct {
		UID       string `json:"uid"`
		Nickname  string `json:"nickname,omitempty"`
		Realm     string `json:"realm"`
		Disabled  bool   `json:"disabled"`
		Status    string `json:"status"`
		Detail    string `json:"detail,omitempty"`
		UpdatedAt string `json:"updated_at,omitempty"`
	}
	todayAccounts := make([]todayAccountItem, 0)
	cnAccounts, todayChecked := 0, 0
	if h.cfg.Pool != nil {
		for _, st := range h.cfg.Pool.List() {
			a := h.cfg.Pool.AuthByUID(st.UID)
			if a != nil && !h.isAccountVisibleTo(a, user) {
				continue
			}
			realm := "cn"
			if a != nil && a.IsGlobal() {
				realm = "global"
			}
			item := todayAccountItem{
				UID:      st.UID,
				Nickname: st.Nickname,
				Realm:    realm,
				Disabled: st.Disabled,
				Status:   "pending",
			}
			if st.Disabled {
				item.Status = "disabled"
			} else if realm == "global" {
				item.Status = "skipped"
				item.Detail = "国际版无每日签到活动"
			} else {
				cnAccounts++
			}
			if rec, ok := h.cfg.Pool.GetCheckinResultToday(st.UID); ok {
				item.Status = rec.Status
				item.Detail = rec.Detail
				item.UpdatedAt = rec.UpdatedAt.In(cst).Format("15:04:05")
				if realm != "global" && !st.Disabled && (rec.Status == "ok" || rec.Status == "already") {
					todayChecked++
				}
			}
			todayAccounts = append(todayAccounts, item)
		}
	}
	var history []pool.CheckinHistoryEntry
	if h.cfg.Pool != nil {
		history = h.cfg.Pool.GetCheckinHistory(60)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary":        h.buildCheckinSummary(todayChecked, cnAccounts),
		"today_accounts": todayAccounts,
		"history":        history,
		"now_hour_cst":   time.Now().In(cst).Hour(),
	})
}
