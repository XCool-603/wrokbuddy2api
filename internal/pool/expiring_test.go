package pool

import (
	"testing"
	"time"

	"workbuddy2api/internal/auth"
)

// TestExpiringCreditBoostsWeight 快过期积分占比高的号权重大于占比低/无的号（同总量下）。
func TestExpiringCreditBoostsWeight(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "expiring-heavy"})          // 总量相同,快过期占比高
	p.Add(&auth.Auth{UID: "stable-heavy"})            // 总量相同,快过期占比低
	p.SetCreditsDetailed("expiring-heavy", 1000, 900) // 90% 快过期
	p.SetCreditsDetailed("stable-heavy", 1000, 50)    // 5% 快过期

	p.mu.RLock()
	eExp := p.byUID["expiring-heavy"]
	eSta := p.byUID["stable-heavy"]
	maxC := int64(1000)
	now := time.Now()
	wExp := p.weightOf(eExp, maxC, now)
	wSta := p.weightOf(eSta, maxC, now)
	p.mu.RUnlock()

	if wExp <= wSta {
		t.Errorf("expiring-heavy weight %.3f <= stable-heavy %.3f; 快过期积分应加权", wExp, wSta)
	}
	// 差值应约等于 (0.9-0.05)*expiringWeight = 0.85*50 = 42.5
	diff := wExp - wSta
	if diff < 40.0 || diff > 45.0 {
		t.Errorf("weight diff %.3f, want ~42.5 (0.85*expiringWeight)", diff)
	}
}

// TestExpiringClampedToCredits expiring 超过总量/负值时被钳制,不污染权重。
func TestExpiringClampedToCredits(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsDetailed("u1", 100, 9999) // expiring > credits
	p.mu.RLock()
	if p.byUID["u1"].creditsExpiring != 100 {
		t.Errorf("creditsExpiring=%d want 100 (clamped to credits)", p.byUID["u1"].creditsExpiring)
	}
	p.mu.RUnlock()

	p.SetCreditsDetailed("u1", 100, -5) // 负值
	p.mu.RLock()
	if p.byUID["u1"].creditsExpiring != 0 {
		t.Errorf("creditsExpiring=%d want 0 (negative clamped)", p.byUID["u1"].creditsExpiring)
	}
	p.mu.RUnlock()
}

// TestSetCreditsLeavesExpiringUnchanged 旧 SetCredits 只更新总量,不清 expiring(向后兼容)。
func TestSetCreditsLeavesExpiringUnchanged(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsDetailed("u1", 500, 200)
	p.SetCredits("u1", 600) // 旧入口只更新总量
	p.mu.RLock()
	e := p.byUID["u1"]
	if e.credits != 600 {
		t.Errorf("credits=%d want 600", e.credits)
	}
	if e.creditsExpiring != 200 {
		t.Errorf("creditsExpiring=%d want 200 (SetCredits 不应清)", e.creditsExpiring)
	}
	p.mu.RUnlock()
}

// TestExpiringStrictlyPreferredOverNonExpiring 只要池内存在可用快过期积分账号（哪怕占比很小），
// 付费/未知模型选号必须绝对优先消耗它，绝不选无快过期积分的高余额/低单价账号。
func TestExpiringStrictlyPreferredOverNonExpiring(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.Add(&auth.Auth{UID: "small-expiring"})
	p.Add(&auth.Auth{UID: "rich-stable"})
	// 复现真实池子形态：small-expiring 占比极低 (18/562)，rich-stable 余额极高 (3138) 且无快过期积分
	p.SetCreditsDetailed("small-expiring", 562, 18)
	p.SetCreditsDetailed("rich-stable", 3138, 0)
	// 即便 rich-stable 实测单价更低或处于 tier 1 未知层，也不能压过快过期积分
	p.NoteModelCost("small-expiring", "glm-5.3", 1.2, 1000)
	p.NoteModelCost("rich-stable", "glm-5.3", 0.5, 1000)

	for i := 0; i < 30; i++ {
		got := p.PickExcludingForRealm(nil, "glm-5.3", "")
		if got == nil || got.UID != "small-expiring" {
			t.Fatalf("第 %d 次选中 %v，want small-expiring（必须先消耗快过期积分）", i, got)
		}
	}
}

// TestExpiringEarliestDeadlineFirst 多个账号都有快过期积分时，必须先消耗最早到期的梯队。
func TestExpiringEarliestDeadlineFirst(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.Add(&auth.Auth{UID: "exp-later"})
	p.Add(&auth.Auth{UID: "exp-soonest"})

	now := time.Now()
	p.SetCreditsWithExpiry("exp-later", 500, 400, now.Add(5*24*time.Hour))
	p.SetCreditsWithExpiry("exp-soonest", 500, 50, now.Add(2*time.Hour))

	for i := 0; i < 30; i++ {
		got := p.PickExcludingForRealm(nil, "gpt-5.6", "")
		if got == nil || got.UID != "exp-soonest" {
			t.Fatalf("第 %d 次选中 %v，want exp-soonest（最早到期积分优先）", i, got)
		}
	}
}

// TestExpiringDoesNotOverrideFreeModel 若当前模型已有实测免费的账号（tier 0），不抢占快过期账号。
func TestExpiringDoesNotOverrideFreeModel(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.Add(&auth.Auth{UID: "free-acct"})
	p.Add(&auth.Auth{UID: "exp-acct"})
	p.SetCreditsDetailed("free-acct", 100, 0)
	p.SetCreditsDetailed("exp-acct", 500, 500)
	p.NoteModelCost("free-acct", "hy4free", 0, 1000)
	p.NoteModelCost("exp-acct", "hy4free", 1.5, 1000)

	for i := 0; i < 20; i++ {
		got := p.PickExcludingForRealm(nil, "hy4free", "")
		if got == nil || got.UID != "free-acct" {
			t.Fatalf("第 %d 次选中 %v，want free-acct（免费模型优先走免费号）", i, got)
		}
	}
}

// TestExpiringOverflowWhenInFlightFull 快过期账号在途占满时自动溢流到常规账号。
func TestExpiringOverflowWhenInFlightFull(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetMaxInFlight(1)
	p.Add(&auth.Auth{UID: "exp1"})
	p.Add(&auth.Auth{UID: "stable1"})
	p.SetCreditsDetailed("exp1", 500, 100)
	p.SetCreditsDetailed("stable1", 500, 0)

	first := p.PickExcludingForRealm(nil, "glm-5.3", "")
	if first == nil || first.UID != "exp1" {
		t.Fatalf("首次应选中 exp1, got %v", first)
	}
	if !p.Acquire("exp1") {
		t.Fatal("Acquire(exp1) failed")
	}
	defer p.Release("exp1")

	second := p.PickExcludingForRealm(nil, "glm-5.3", "")
	if second == nil || second.UID != "stable1" {
		t.Fatalf("exp1 满载时应溢流到 stable1, got %v", second)
	}
}

// TestExpiringDeadlinePersistAndClear 验证 creditsExpiringAt 持久化并在耗尽时清空。
func TestExpiringDeadlinePersistAndClear(t *testing.T) {
	dir := t.TempDir()
	fp := dir + "/state.json"
	expAt := time.Now().Add(4 * time.Hour).Truncate(time.Second)

	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.SetCreditsWithExpiry("u1", 100, 20, expAt)
	p.Flush()

	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	st, ok := p2.Status("u1")
	if !ok {
		t.Fatal("missing u1 after reload")
	}
	if !st.CreditsExpiringAt.Equal(expAt) {
		t.Errorf("CreditsExpiringAt=%v want %v", st.CreditsExpiringAt, expAt)
	}

	p2.NoteModelCost("u1", "glm-5.3", 20, 1000)
	stAfter, _ := p2.Status("u1")
	if stAfter.CreditsExpiring != 0 || !stAfter.CreditsExpiringAt.IsZero() {
		t.Errorf("耗尽快过期积分后应清空到期时间: %+v", stAfter)
	}
}

// TestHasMoreUrgentExpiring 验证粘性账号让路判定逻辑。
func TestHasMoreUrgentExpiring(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "sticky-stable"})
	p.Add(&auth.Auth{UID: "exp-soon"})
	p.Add(&auth.Auth{UID: "exp-late"})
	now := time.Now()
	p.SetCreditsDetailed("sticky-stable", 1000, 0)
	p.SetCreditsWithExpiry("exp-soon", 500, 100, now.Add(2*time.Hour))
	p.SetCreditsWithExpiry("exp-late", 500, 100, now.Add(48*time.Hour))

	if !p.HasMoreUrgentExpiring("sticky-stable", "glm-5.3", "", "") {
		t.Error("无快过期积分的粘性账号应让位于快过期账号")
	}
	if !p.HasMoreUrgentExpiring("exp-late", "glm-5.3", "", "") {
		t.Error("较晚过期梯队应让位于更早过期梯队")
	}
	if p.HasMoreUrgentExpiring("exp-soon", "glm-5.3", "", "") {
		t.Error("本身已在最早到期梯队时不应让路")
	}
}

// TestExpiringBeyond7DaysOrderedByDeadline 验证超出 7 天窗时（如 10 天 vs 25 天 vs 永不过期），
// 依然严格按过期时间从近到远优先使用，全部有限到期包都优先于无到期包。
func TestExpiringBeyond7DaysOrderedByDeadline(t *testing.T) {
	withNoPickGap(t)
	p := New("")
	p.SetCostExploreInterval(0)
	p.Add(&auth.Auth{UID: "acc-perm"})
	p.Add(&auth.Auth{UID: "acc-25d"})
	p.Add(&auth.Auth{UID: "acc-10d"})

	now := time.Now()
	p.SetCreditsWithBuckets("acc-perm", 5000, 0, time.Time{}, time.Time{})
	p.SetCreditsWithBuckets("acc-25d", 400, 0, time.Time{}, now.Add(25*24*time.Hour))
	p.SetCreditsWithBuckets("acc-10d", 300, 0, time.Time{}, now.Add(10*24*time.Hour))

	for i := 0; i < 20; i++ {
		got := p.PickExcludingForRealm(nil, "deepseek-v4.1-flash", "")
		if got == nil || got.UID != "acc-10d" {
			t.Fatalf("第 %d 次选中 %v，want acc-10d（10天包必须优先于25天包与无到期包）", i, got)
		}
	}
}
