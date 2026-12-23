package pool

import "time"

var checkinCSTZone = time.FixedZone("CST", 8*3600)

const maxCheckinHistoryEntries = 60

// CheckinRecord 记录单个账号在当前北京时间自然日内的签到状态与回执。
type CheckinRecord struct {
	Status    string    `json:"status"`
	Detail    string    `json:"detail,omitempty"`
	DateCST   string    `json:"date_cst"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CheckinRunSummary 记录最近一次全池签到的执行摘要。
type CheckinRunSummary struct {
	LastRunAt time.Time `json:"last_run_at"`
	DateCST   string    `json:"date_cst"`
	Trigger   string    `json:"trigger,omitempty"`
	Total     int       `json:"total"`
	OK        int       `json:"ok"`
	Already   int       `json:"already"`
	Fail      int       `json:"fail"`
	Skipped   int       `json:"skipped"`
}

// CheckinHistoryAccount 记录单次签到批次内单个账号的结果快照。
type CheckinHistoryAccount struct {
	UID      string `json:"uid"`
	Nickname string `json:"nickname,omitempty"`
	Status   string `json:"status"`
	Credits  *int64 `json:"credits,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// CheckinHistoryEntry 记录一次签到批次（定时/启动/补签/手动）的持久化历史。
type CheckinHistoryEntry struct {
	DateCST string                  `json:"date_cst"`
	At      time.Time               `json:"at"`
	Trigger string                  `json:"trigger"`
	Total   int                     `json:"total"`
	OK      int                     `json:"ok"`
	Already int                     `json:"already"`
	Fail    int                     `json:"fail"`
	Skipped int                     `json:"skipped"`
	Details []CheckinHistoryAccount `json:"details,omitempty"`
}

func todayCSTDate() string {
	return time.Now().In(checkinCSTZone).Format("2006-01-02")
}

// SetCheckinResult 写入账号今日签到状态并标记待落盘（重启不丢失）。
func (p *Pool) SetCheckinResult(uid, status, detail string) {
	if p == nil || uid == "" || status == "" {
		return
	}
	now := time.Now()
	p.checkinMu.Lock()
	if p.checkins == nil {
		p.checkins = make(map[string]CheckinRecord)
	}
	p.checkins[uid] = CheckinRecord{
		Status:    status,
		Detail:    detail,
		DateCST:   now.In(checkinCSTZone).Format("2006-01-02"),
		UpdatedAt: now,
	}
	p.checkinMu.Unlock()
	p.dirty.Store(true)
}

// GetCheckinResultToday 返回账号在今日北京时间（CST）内的签到状态。
func (p *Pool) GetCheckinResultToday(uid string) (CheckinRecord, bool) {
	if p == nil || uid == "" {
		return CheckinRecord{}, false
	}
	today := todayCSTDate()
	p.checkinMu.RLock()
	defer p.checkinMu.RUnlock()
	if p.checkins == nil {
		return CheckinRecord{}, false
	}
	rec, ok := p.checkins[uid]
	if !ok || rec.DateCST != today {
		return CheckinRecord{}, false
	}
	return rec, true
}

// SetCheckinRunSummary 记录最近一次全池签到统计摘要。
func (p *Pool) SetCheckinRunSummary(trigger string, total, okN, alreadyN, failN, skipN int) {
	if p == nil {
		return
	}
	now := time.Now()
	p.checkinMu.Lock()
	p.checkinSummary = &CheckinRunSummary{
		LastRunAt: now,
		DateCST:   now.In(checkinCSTZone).Format("2006-01-02"),
		Trigger:   trigger,
		Total:     total,
		OK:        okN,
		Already:   alreadyN,
		Fail:      failN,
		Skipped:   skipN,
	}
	p.checkinMu.Unlock()
	p.dirty.Store(true)
}

// RecordCheckinRun 更新最近一次摘要并追加一条持久化签到历史记录（保留最近 60 批）。
func (p *Pool) RecordCheckinRun(trigger string, total, okN, alreadyN, failN, skipN int, details []CheckinHistoryAccount) {
	if p == nil {
		return
	}
	now := time.Now()
	dateCST := now.In(checkinCSTZone).Format("2006-01-02")
	var detailsCopy []CheckinHistoryAccount
	if len(details) > 0 {
		detailsCopy = make([]CheckinHistoryAccount, len(details))
		copy(detailsCopy, details)
	}
	p.checkinMu.Lock()
	p.checkinSummary = &CheckinRunSummary{
		LastRunAt: now,
		DateCST:   dateCST,
		Trigger:   trigger,
		Total:     total,
		OK:        okN,
		Already:   alreadyN,
		Fail:      failN,
		Skipped:   skipN,
	}
	p.checkinHistory = append(p.checkinHistory, CheckinHistoryEntry{
		DateCST: dateCST,
		At:      now,
		Trigger: trigger,
		Total:   total,
		OK:      okN,
		Already: alreadyN,
		Fail:    failN,
		Skipped: skipN,
		Details: detailsCopy,
	})
	if len(p.checkinHistory) > maxCheckinHistoryEntries {
		p.checkinHistory = append([]CheckinHistoryEntry(nil), p.checkinHistory[len(p.checkinHistory)-maxCheckinHistoryEntries:]...)
	}
	p.checkinMu.Unlock()
	p.dirty.Store(true)
}

// GetCheckinHistory 按时间倒序返回最近 limit 条签到历史记录。
func (p *Pool) GetCheckinHistory(limit int) []CheckinHistoryEntry {
	if p == nil {
		return nil
	}
	p.checkinMu.RLock()
	defer p.checkinMu.RUnlock()
	n := len(p.checkinHistory)
	if n == 0 {
		return nil
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]CheckinHistoryEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		entry := p.checkinHistory[i]
		if len(entry.Details) > 0 {
			dc := make([]CheckinHistoryAccount, len(entry.Details))
			copy(dc, entry.Details)
			entry.Details = dc
		}
		out = append(out, entry)
	}
	return out
}

// GetCheckinRunSummary 返回最近一次全池签到摘要（若已跨日仍保留上次运行记录供界面参考）。
func (p *Pool) GetCheckinRunSummary() *CheckinRunSummary {
	if p == nil {
		return nil
	}
	p.checkinMu.RLock()
	defer p.checkinMu.RUnlock()
	if p.checkinSummary == nil {
		return nil
	}
	cp := *p.checkinSummary
	return &cp
}

// HasPendingCNCheckinToday 返回今日北京时间（CST）内尚未成功签到（非 ok 且非 already）的可用 CN 账号数量。
func (p *Pool) HasPendingCNCheckinToday() int {
	if p == nil {
		return 0
	}
	today := todayCSTDate()
	statuses := p.List()
	pending := 0
	p.checkinMu.RLock()
	defer p.checkinMu.RUnlock()
	for _, st := range statuses {
		if st.Disabled {
			continue
		}
		a := p.AuthByUID(st.UID)
		if a == nil || a.RefreshTokenValue() == "" || a.IsGlobal() {
			continue
		}
		rec, ok := p.checkins[st.UID]
		if ok && rec.DateCST == today && (rec.Status == "ok" || rec.Status == "already") {
			continue
		}
		pending++
	}
	return pending
}

// exportCheckinState 导出签到运行态快照（供 persist.go 落盘与 Redis 镜像）。
func (p *Pool) exportCheckinState() (map[string]CheckinRecord, *CheckinRunSummary, []CheckinHistoryEntry) {
	today := todayCSTDate()
	p.checkinMu.RLock()
	defer p.checkinMu.RUnlock()
	var checkins map[string]CheckinRecord
	if len(p.checkins) > 0 {
		checkins = make(map[string]CheckinRecord, len(p.checkins))
		for uid, rec := range p.checkins {
			if rec.DateCST == today {
				checkins[uid] = rec
			}
		}
		if len(checkins) == 0 {
			checkins = nil
		}
	}
	var summary *CheckinRunSummary
	if p.checkinSummary != nil {
		cp := *p.checkinSummary
		summary = &cp
	}
	var history []CheckinHistoryEntry
	if len(p.checkinHistory) > 0 {
		history = make([]CheckinHistoryEntry, len(p.checkinHistory))
		for i, h := range p.checkinHistory {
			history[i] = h
			if len(h.Details) > 0 {
				dc := make([]CheckinHistoryAccount, len(h.Details))
				copy(dc, h.Details)
				history[i].Details = dc
			}
		}
	}
	return checkins, summary, history
}

// importCheckinState 从持久化快照恢复签到记录与历史。
func (p *Pool) importCheckinState(checkins map[string]CheckinRecord, summary *CheckinRunSummary, history []CheckinHistoryEntry) {
	today := todayCSTDate()
	p.checkinMu.Lock()
	defer p.checkinMu.Unlock()
	if len(checkins) > 0 {
		p.checkins = make(map[string]CheckinRecord, len(checkins))
		for uid, rec := range checkins {
			if rec.DateCST == today {
				p.checkins[uid] = rec
			}
		}
	}
	if summary != nil {
		cp := *summary
		p.checkinSummary = &cp
	}
	if len(history) > 0 {
		if len(history) > maxCheckinHistoryEntries {
			history = history[len(history)-maxCheckinHistoryEntries:]
		}
		p.checkinHistory = append([]CheckinHistoryEntry(nil), history...)
	}
}
