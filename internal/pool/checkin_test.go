package pool

import (
	"path/filepath"
	"testing"

	"workbuddy2api/internal/auth"
)

func TestCheckinPersistenceAndPendingCount(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")

	p := New(fp)
	defer p.Close()

	cn1 := &auth.Auth{UID: "cn-1", Nickname: "one", RefreshToken: "rt-1"}
	cn1.SetRealm("cn")
	cn2 := &auth.Auth{UID: "cn-2", Nickname: "two", RefreshToken: "rt-2"}
	cn2.SetRealm("cn")
	gl := &auth.Auth{UID: "gl-1", Nickname: "gl", RefreshToken: "rt-gl"}
	gl.SetRealm("global")
	p.Add(cn1)
	p.Add(cn2)
	p.Add(gl)

	if got := p.HasPendingCNCheckinToday(); got != 2 {
		t.Fatalf("expected 2 pending CN accounts, got %d", got)
	}

	p.SetCheckinResult("cn-1", "ok", "")
	p.SetCheckinResult("cn-2", "fail", "timeout")
	credits := int64(500)
	p.RecordCheckinRun("auto", 3, 1, 0, 1, 1, []CheckinHistoryAccount{
		{UID: "cn-1", Nickname: "one", Status: "ok", Credits: &credits},
		{UID: "cn-2", Nickname: "two", Status: "fail", Detail: "timeout"},
	})

	if got := p.HasPendingCNCheckinToday(); got != 1 {
		t.Fatalf("expected 1 pending CN account after cn-1 succeeded, got %d", got)
	}

	// 强制落盘并重启新 Pool 验证持久化恢复
	p.mu.Lock()
	p.saveLocked()
	p.mu.Unlock()

	p2 := New(fp)
	defer p2.Close()
	rec1, ok := p2.GetCheckinResultToday("cn-1")
	if !ok || rec1.Status != "ok" {
		t.Fatalf("expected cn-1 checkin ok after reload, got ok=%v rec=%+v", ok, rec1)
	}
	hist := p2.GetCheckinHistory(10)
	if len(hist) != 1 || hist[0].OK != 1 || hist[0].Fail != 1 || hist[0].Trigger != "auto" {
		t.Fatalf("unexpected persisted checkin history: %+v", hist)
	}
}
