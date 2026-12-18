// 选号：Pick 簇（healthy 三因子加权 Top5 短名单 + 加权随机 + 全冷却兜底 + 在途占满过滤）。
package pool

import (
	"log"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/logfmt"
)

// Pick 单一选号入口（无请求级轮换、无 realm 过滤，模型感知）。
// DeptestOnly: 全库仅 pool 包测试引用；生产选号全走 PickExcludingForRealm /
// PickByUIDForModel。保留是因为测试需要无轮换/无 realm 的最小选号原语；
// 迁 export_test.go 不可行——export_test 对包外不可见，而本方法的语义文档
// （挑选策略全文）对生产簇（pick 私有实现）仍有维护参考价值。
// 挑选策略：healthy 账号中按三因子权重取前 5 名，再在 Top5 内按同一权重加权随机抽签，
// 意图是打散热点，避免永远打同一个账号。
// model 非空时启用 6004 模型级冷却豁免（healthyForModel）；空则等价账号级 healthy。
// 需要请求级轮换（tried）或分池（realm）时用 PickExcludingForRealm。
// Pick 单一选号入口（无请求级轮换、无 realm 过滤，模型感知）。
// DeptestOnly: 全库仅 pool 包测试引用；生产选号全走 PickExcludingForRealm /
// PickByUIDForModel。保留是因为测试需要无轮换/无 realm 的最小选号原语；
// 迁 export_test.go 不可行——export_test 对包外不可见，而本方法的语义文档
// （挑选策略全文）对生产簇（pick 私有实现）仍有维护参考价值。
// 挑选策略：healthy 账号中按三因子权重取前 5 名，再在 Top5 内按同一权重加权随机抽签，
// 意图是打散热点，避免永远打同一个账号。
// model 非空时启用 6004 模型级冷却豁免（healthyForModel）；空则等价账号级 healthy。
// 需要请求级轮换（tried）或分池（realm）时用 PickExcludingForRealm。
func (p *Pool) Pick(model string) *auth.Auth {
	return p.pick(nil, model, "", "")
}

// pick 在 healthy 候选集中按三因子权重加权随机选出账号，并记录 lastUsed（防并发撞号）。
// 候选集是 top5 近似：先按三因子权重（weightOf）降序取前 5（credits 只是权重的一个因子，
// 闲置补偿与成功率同样决定谁进短名单），再在 top5 内做防撞号过滤。
// 并发防雪崩：跳过 lastUsed 距今 < minPickGap 的账号（除非 top5 全部刚被用过，
// 此时退回最近最少使用 LRU 账号），迫使高并发请求发散，而不是全部撞同一高分账号。
// minPickGap=0（测试用）时过滤恒通过，退化为纯加权随机。
// reqModel 非空时把健康口径换成 healthyForModel（6004 模型豁免生效；PickExcluding 传 ""）。
// realm 非空时候选过滤叠加 Realm()==realm 谓词（分池选号域；PickExcluding 传 ""）。
// IsOwnerMatch 检查账号 owner 是否匹配请求者身份（支持 user.ID|username 复合参数与公共账号判断）。
func IsOwnerMatch(acctOwner, reqOwner string) bool {
	if reqOwner == "" || reqOwner == "admin" || reqOwner == "u_admin" {
		return true
	}
	if acctOwner == "public" {
		return true
	}
	if acctOwner == reqOwner {
		return true
	}
	if strings.Contains(reqOwner, "|") {
		for _, part := range strings.Split(reqOwner, "|") {
			if part != "" && acctOwner == part {
				return true
			}
		}
	}
	return false
}

// pick 在 healthy 候选集中按三因子权重加权随机选出账号，并记录 lastUsed（防并发撞号）。
// 候选集是 top5 近似：先按三因子权重（weightOf）降序取前 5（credits 只是权重的一个因子，
// 闲置补偿与成功率同样决定谁进短名单），再在 top5 内做防撞号过滤。
// 并发防雪崩：跳过 lastUsed 距今 < minPickGap 的账号（除非 top5 全部刚被用过，
// 此时退回最近最少使用 LRU 账号），迫使高并发请求发散，而不是全部撞同一高分账号。
// minPickGap=0（测试用）时过滤恒通过，退化为纯加权随机。
// reqModel 非空时把健康口径换成 healthyForModel（6004 模型豁免生效；PickExcluding 传 ""）。
// realm 非空时候选过滤叠加 Realm()==realm 谓词（分池选号域；PickExcluding 传 ""）。
// owner 非空时候选过滤限定 ownerMatch(e.a.Owner, owner)。
// 注意：模型豁免只进 normal 选号（候选 healthy 判定）；全冷却兜底不参与模型豁免——
// 兜底本来就是在"无任何 direct 可用"时的降级，切模型可用性已在 normal 阶段体现。
func (p *Pool) pick(tried map[string]bool, reqModel, realm string, owner string) *auth.Auth {
	return p.pickInternal(tried, reqModel, realm, owner, true)
}

func (p *Pool) pickInternal(tried map[string]bool, reqModel, realm string, owner string, allowCooldownFallback bool) *auth.Auth {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	// 惰性清理过期的 6004 模型级冷却与成本台账（两者的 map 都不无限膨胀；
	// status 只读遍历天然跳过过期项，但内存条目必须在此真正删除）。
	for _, e := range p.byUID {
		e.pruneExpiredModelCooldowns(now)
		e.pruneExpiredModelCosts(now)
	}
	realmOK := func(e *entry) bool { return realm == "" || e.a.Realm() == realm }
	ownerOK := func(e *entry) bool {
		if owner == "" || owner == "admin" || owner == "u_admin" {
			return true // 管理员或未限定 owner 可用全部账号（包含公共账号与所有用户账号）
		}
		acctOwner := e.a.OwnerValue()
		// 公共账号（标记为 public 的公共池账号）对普通用户开放调度
		if acctOwner == "public" {
			return true
		}
		// 私有账号：仅属于当前用户
		return IsOwnerMatch(acctOwner, owner)
	}
	healthyOf := func(e *entry) bool { return realmOK(e) && ownerOK(e) && e.healthy(now) }
	if reqModel != "" {
		healthyOf = func(e *entry) bool { return realmOK(e) && ownerOK(e) && e.healthyForModel(now, reqModel) }
	}
	var cands []*entry
	hasHealthyInFlight := false
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if !healthyOf(e) {
			continue
		}
		if p.inFlightFull(e) {
			hasHealthyInFlight = true
			continue // 在途占满：跳过（max=0 不限时不触发）
		}
		cands = append(cands, e)
	}
	if len(cands) == 0 {
		if hasHealthyInFlight {
			// 修复并发排队：池中有健康的账号，只是正在处理在途请求（名额满载）。
			// 此时绝不能降级去捞正在冷却的账号送死，返回 nil 让上层并发队列排队等待健康账号释放！
			return nil
		}
		if !allowCooldownFallback {
			return nil
		}
		// 全冷却兜底：无 healthy 候选时，从冷却账号里选 until 最早到期的一个
		// （熔断/冷却共用 expiry 口径，取较早截止者）。禁用的账号永不参与兜底。
		return p.pickEarliestExpiryLocked(tried, now, realm, owner, reqModel)
	}
	// top5 短名单按三因子权重降序截断（而非 credits 单纯降序）：否则闲置补偿
	// 根本进不了短名单决策，低 credits 但久置的账号会永远排不进 top5。
	// maxCredits 统一用**全集口径**（tier 过滤前的全部 healthy 候选）：截断排序与
	// 抽签权重共享同一基准，两个阶段权重可比（旧实现 pickWeighted 在 eligible 子集
	// 上重取 max，全集最大 credits 号被 minPickGap 挤出后子集 max 偏小，剩余号的
	// credits 比例整体膨胀 k=全集max/子集max，credits 项相对 idle/success 被放大）。
	var maxCredits int64
	for _, e := range cands {
		if e.credits > maxCredits {
			maxCredits = e.credits
		}
	}
	// 权重与成本分层**各算一次、全程复用**（weighted 结构体定义见包级注释）：
	// weightOf 每候选一次（预计算存入 ws.w），costTier/modelCostOf 同样每候选一次
	// （存入 ws.tier/ws.cost1k）——sort 比较器与 pickWeighted 都只读缓存字段，
	// 不再现算。比较器内现算会翻成 O(n log n) 次冗余浮点/map 查找（46 账号约
	// 500 次比较），旧实现在此翻过车。
	// 成本分层：reqModel 非空时，按该模型的实测扣费把候选分层，只保留最优层。
	//   0 = 已实测免费（限免期/夜间免费的号，最强偏好）
	//   1 = 无观测（含观测过期）
	//   2 = 已实测收费
	// 为什么"无观测"排在"已实测收费"之前：新号的限免状态只能靠实测发现，
	// 若已知收费的号恒压过未知号，那台免费的号永远轮不到，也就永远学不到。
	// 为什么用硬过滤而非仅排序：pickWeighted 会在候选内加权随机，只排序的话
	// 收费号仍有机会抽中，达不到"优先免费"的语义。
	costTier := func(e *entry) (int, float64) {
		mc, ok := e.modelCostOf(reqModel, now)
		if !ok {
			return 1, 0
		}
		if mc.CostPer1k <= 0 {
			return 0, 0
		}
		return 2, mc.CostPer1k
	}
	bestTier := 2
	hasTier1 := false
	explored := false // 本次 pick 是否切了探索层（事件日志在选中号确定后打）
	for _, e := range cands {
		if ti, _ := costTier(e); ti < bestTier {
			bestTier = ti
		}
	}
	// 条件探索（issue #136 方案 a′，语义契约七条见设计报告 §2.1）：tier 0 垄断层
	// 存在（bestTier==0 且 reqModel 非空）且候选含 tier 1（冻结存在）且距上次
	// 探索 ≥ 窗口（零值 timer=从未探索→首次满足即探）时，本次 pick 生效层切
	// tier 1-only——探索=搭车改道，把一个既有真实用户请求改道给未知号（零新增
	// 上游请求；IP 维度零增量，WAF 友好）。成功 → NoteModelCost 首观测 → 毕业
	// （tier 0/2，下一轮 pick 立即生效）；失败 → 既有错误策略照常，无探测风暴。
	// hasTier1 复用本循环上方 costTier 的预计算口径（每候选一次的契约不变）——
	// 下方 ws 构建循环顺带置位，不在判定处再算一遍。timer 同锁写入：并发 pick
	// 串行进入写锁，只有一个进入者能通过窗口判定（天然防重复探索）。
	// key = realm + "\x1f" + reqModel：同模型名可跨域，探索节奏按 (域, 模型)
	// 独立；realm==""（Pick 老语义）单独成键。
	if p.costExploreInterval > 0 && bestTier == 0 && reqModel != "" {
		for _, e := range cands {
			if ti, _ := costTier(e); ti == 1 {
				hasTier1 = true
				break
			}
		}
		key := realm + "\x1f" + reqModel
		if hasTier1 && now.Sub(p.exploreLast[key]) >= p.costExploreInterval {
			p.exploreLast[key] = now
			p.costExploreEvents++
			bestTier = 1
			explored = true
		}
	}
	ws := make([]weighted, 0, len(cands))
	if expCohort, useExpiring := filterExpiringCohort(cands); useExpiring && (bestTier > 0 || reqModel == "") {
		// 快过期积分绝对优先（issue:积分过期）：仅在无已知免费账号（bestTier > 0 或未指定模型）时生效，
		// 避免把快过期积分浪费在可免费调用的模型上；一旦进入付费/未知路径，排除所有无快过期积分的账号，
		// 并只从最早到期梯队（minExpireAt + expiringCohortWindow）中挑选，防止到期作废。
		for _, e := range expCohort {
			ti, ci := costTier(e)
			ws = append(ws, weighted{e: e, w: p.weightOf(e, maxCredits, now), tier: ti, cost1k: ci})
		}
		shuffleEqualWeights(ws, now)
		sort.SliceStable(ws, func(i, j int) bool {
			ti, tj := effectiveExpireTime(ws[i].e), effectiveExpireTime(ws[j].e)
			if !ti.Equal(tj) {
				if ti.IsZero() {
					return false
				}
				if tj.IsZero() {
					return true
				}
				return ti.Before(tj)
			}
			if ws[i].w != ws[j].w {
				return ws[i].w > ws[j].w
			}
			return ws[i].e.a.UID < ws[j].e.a.UID
		})
	} else {
		for _, e := range cands {
			ti, ci := costTier(e)
			if ti == bestTier {
				ws = append(ws, weighted{e: e, w: p.weightOf(e, maxCredits, now), tier: ti, cost1k: ci})
			}
		}
		// 等权重洗牌：仅当存在权重并列（epsilon 比较，防浮点微差让洗牌静默失效）且
		// 候选数超过 top5 时，才对 ws 做 Fisher-Yates 洗牌（且**不消耗 p.randInt64N
		// 注入源**，避免改变 pickWeighted 的确定性语义，见 TestPickDeterministicViaSet
		// RandomSource）。权重全等或存在并列时，按字典序截断会让 uid 靠后的账号永远
		// 进不了 top5（惊群测试 c00 集中 79/100 的根因：c05..c09 被字典序截断、LRU
		// 兜底又只在 top5 内转）。洗牌用独立的 time-seeded 源，只在截断边界制造等
		// 权重随机次序，不影响加权抽签本身的确定性。
		shuffleEqualWeights(ws, now)
		sort.SliceStable(ws, func(i, j int) bool {
			// costTier 硬过滤后 ws 全员同层，但仍按 cost1k 升序排（tier 2 层内单价低者
			// 在前；tier 0/1 层 cost1k 恒 0，本比较退化为权重比较）——读缓存字段不现算。
			if ws[i].cost1k != ws[j].cost1k {
				return ws[i].cost1k < ws[j].cost1k // 收费层：单价低的在前
			}
			if ws[i].w != ws[j].w {
				return ws[i].w > ws[j].w
			}
			return ws[i].e.a.UID < ws[j].e.a.UID // 稳定兜底（洗牌后此项几乎不触发）
		})
	}
	cands = cands[:0]
	for _, c := range ws {
		cands = append(cands, c.e)
	}
	// candsAll 保留截断前的全候选（权重降序），供 LRU 兜底在全量范围选最旧者，
	// 避免 top5 字典序截断把等权重靠后账号饿死（惊群根因之一）。
	candsAll := cands
	if len(cands) > 5 {
		cands = cands[:5]
	}
	// 防并发撞号：在持锁内基于「上次选中时刻」过滤，但同一批并发 goroutine 会串行进入
	// 本函数（写锁），每个进入者都把 lastUsed 置为 now —— 于是同一瞬间的第 2..N 个
	// 进入者看到前一个账号 lastUsed==now（距今 0 < minPickGap），被自然挤向其他账号。
	// 关键：lastUsed 在锁内赋值，使时间窗口判定在并发下可重入（此前 Acquire 在锁外，
	// 多个 goroutine 在窗口内同时通过校验造成惊群，TestPickAntiThunderingHerd 实证）。
	// 注意：先截断后过滤（截断边界内被挤出的号不回填）——与旧实现语义严格一致。
	eligible := make([]weighted, 0, len(cands))
	for _, we := range ws[:min(len(ws), 5)] {
		if now.Sub(we.e.lastUsed) >= minPickGap {
			eligible = append(eligible, we)
		}
	}
	var e *entry
	if len(eligible) == 0 {
		// top5 全部刚被用过：LRU 兜底，在**全候选 candsAll**（非仅 top5）里选最旧者。
		// 用 usedSeq 单调序号而非 lastUsed 墙钟比较：Windows 等平台 time.Now() 精度
		// ~0.5ms，快速连续选号时所有 lastUsed 完全相等，Before 全 false 会恒选
		// candsAll[0] 导致集中。usedSeq 严格全序，与时间精度无关。
		e = candsAll[0]
		for _, c := range candsAll[1:] {
			if c.usedSeq < e.usedSeq {
				e = c
			}
		}
	} else {
		e = p.pickWeighted(eligible) // eligible 保序 = top5 降序子集，权重直接用预计算值
	}
	if explored {
		// 探索事件日志（§5 可观测性）：选中号此时才确定，故在选中点打出。
		// 毕业结果由相邻的既有日志闭环（免费号无日志、收费号走 NoteModelCost
		// 常规路径）。
		log.Printf("[pool] cost explore model=%s realm=%q acct=%s window=%s",
			reqModel, realm, logfmt.Label(e.a.UID, e.a.Nickname), p.costExploreInterval)
	}
	e.lastUsed = now // 锁内即时标记：下一个进入 pick 的 goroutine 立即看到本号已用
	p.pickSeq++
	e.usedSeq = p.pickSeq // 单调序号：保证 usedSeq 严格全序（防惊群/LRU 的权威依据）
	return e.a
}

// pickEarliestExpiryLocked 全冷却兜底：在非禁用的软冷却/熔断账号中选截止最早的一个。
// 分级：disabled 永不参与；CoolHard（余额耗尽，等签到的号）同样排除——调了必 402，浪费轮换并产生噪音日志；
// CoolSoft 与熔断号允许参与（可能已恢复，失败成本仅一轮换）。
// 被 tried 排除、在途占满的账号同样跳过（维持请求级轮换 + 租约语义）。无任何可用返回 nil。
func (p *Pool) pickEarliestExpiryLocked(tried map[string]bool, now time.Time, realm string, owner string, reqModel string) *auth.Auth {
	var best *entry
	for uid, e := range p.byUID {
		if tried != nil && tried[uid] {
			continue
		}
		if realm != "" && e.a.Realm() != realm {
			continue // 域过滤：池内跨 realm 的冷却账号不参与本 realm 兜底
		}
		if owner != "" && owner != "admin" && owner != "u_admin" {
			// 普通用户兜底隔离：使用自己名下账号或公共/未指定账号
			if !IsOwnerMatch(e.a.OwnerValue(), owner) {
				continue
			}
		}
		if e.disabled || e.manualDisabled {
			continue // 禁用/手动停用的账号永不参与兜底
		}
		if e.coolKind == CoolHard && !e.until.IsZero() && now.Before(e.until) {
			continue // 余额耗尽号（处于有效 hard 冷却期）不参与兜底：等签到恢复，调了必 402
		}
		if reqModel != "" && e.modelCooled(now, reqModel) {
			continue // 该模型在当前账号上正处于明确限流期（6004），不兜底该模型
		}
		if p.inFlightFull(e) {
			continue
		}
		exp := e.expiry(now)
		if exp.IsZero() {
			continue
		}
		if best == nil || exp.Before(best.expiry(now)) {
			best = e
		}
	}
	if best == nil {
		return nil
	}
	log.Printf("WARN: [pool] fallback_earliest_expiry acct=%s until=%s kind=%s", logfmt.Label(best.a.UID, best.a.Nickname), best.expiry(now).Format(time.RFC3339), best.fallbackKind(now))
	best.lastUsed = time.Now()
	// 兜底同样是「选中」，必须与 pick() 正常路径、粘性命中路径（PickByUIDForModel）
	// 一样推进 usedSeq/pickSeq：否则被兜底反复选中的账号 usedSeq 恒为 0，在 pick 的
	// LRU 兜底（按 usedSeq 取最旧）眼里永远是「最旧」，刚被用过就被立刻再选——
	// 防集中/防惊群失效（entry.usedSeq 契约：每次被选中时取 p.pickSeq 自增值）。
	p.pickSeq++
	best.usedSeq = p.pickSeq
	return best.a
}

// inFlightFull 报告账号是否已占满在途名额（max=0 不限 → 恒 false）。
// 调用方需已持 p.mu（读锁或写锁均可，本方法只读上限字段）。上限按 realm
// 分档（global 档 maxInFlightGlobal，WAF 403 修复 P1-1；未设置回落 maxInFlight）。
func (p *Pool) inFlightFull(e *entry) bool {
	limit := p.inFlightLimit(e)
	if limit <= 0 {
		return false
	}
	return e.inFlight.Load() >= int64(limit)
}

// minPickGap 防并发撞号窗口：同一账号在该窗口内不重复被选中（除非 top5 全部刚被用过）。
// 生产默认 100ms；纯加权分布测试可临时置 0 关闭防撞号。
var minPickGap = 100 * time.Millisecond

// weighted 单个候选的选号预计算结果：权重（weightOf，每候选一次）+ 成本分层
// （tier/cost1k，每候选一次）。sort 比较器与 pickWeighted 抽签都只读缓存字段，
// 任何一处现算（旧实现在比较器内重算 costTier、在 pickWeighted 内重算 weightOf）
// 都会翻成 O(n log n) 次冗余浮点/map 查找，且引入两阶段口径分裂。
type weighted struct {
	e      *entry
	w      float64
	tier   int     // costTier 结果缓存（0 免费 / 1 无观测 / 2 收费）
	cost1k float64 // CostPer1k 缓存（tier 2 排序用；tier 0/1 恒 0）
}

// shuffleEqualWeights 对存在并列权重的长候选表做 Fisher-Yates 洗牌，避免 top5 截断饿死。
func shuffleEqualWeights(ws []weighted, now time.Time) {
	if len(ws) <= 5 {
		return
	}
	eq := false
	for i := 1; i < len(ws); i++ {
		if math.Abs(ws[i].w-ws[0].w) < weightEpsilon {
			eq = true
			break
		}
	}
	if !eq {
		return
	}
	shuf := rand.New(rand.NewPCG(uint64(now.UnixNano()), uint64(len(ws))))
	shuf.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
}

// expiringCohortWindow 同批快过期梯队的时间容差：与最早到期账号相差在该窗口内的账号
// 允许并行分流（避免突发并发打爆单一账号限流），更晚到期的账号等待前批耗尽后再启用。
const expiringCohortWindow = time.Hour

func effectiveExpireTime(e *entry) time.Time {
	if e == nil {
		return time.Time{}
	}
	if !e.creditsExpiringAt.IsZero() {
		return e.creditsExpiringAt
	}
	return e.nextExpireAt
}

// filterExpiringCohort 从候选集中提取必须优先消耗的快过期/最早到期账号子集。
// 第一优先级：存在 creditsExpiring>0 且 credits>0 的急迫快过期账号梯队；
// 第二优先级：若无窗内快过期账号，但存在有限到期时间（nextExpireAt 非零）的账号，则同样按最早到期梯队优先消耗（10天 < 25天 < 永不过期）；
// 否则返回 nil, false（调用方回落常规选号策略）。
func filterExpiringCohort(cands []*entry) ([]*entry, bool) {
	var exp []*entry
	var minExpireAt time.Time
	for _, e := range cands {
		if e.creditsExpiring > 0 && e.credits > 0 {
			exp = append(exp, e)
			et := effectiveExpireTime(e)
			if !et.IsZero() && (minExpireAt.IsZero() || et.Before(minExpireAt)) {
				minExpireAt = et
			}
		}
	}
	if len(exp) == 0 {
		for _, e := range cands {
			if e.credits > 0 && !e.nextExpireAt.IsZero() {
				exp = append(exp, e)
				if minExpireAt.IsZero() || e.nextExpireAt.Before(minExpireAt) {
					minExpireAt = e.nextExpireAt
				}
			}
		}
	}
	if len(exp) == 0 {
		return nil, false
	}
	if minExpireAt.IsZero() {
		return exp, true
	}
	cutoff := minExpireAt.Add(expiringCohortWindow)
	urgent := make([]*entry, 0, len(exp))
	for _, e := range exp {
		et := effectiveExpireTime(e)
		if !et.IsZero() && !et.After(cutoff) {
			urgent = append(urgent, e)
		}
	}
	if len(urgent) == 0 {
		return exp, true
	}
	return urgent, true
}

// HasMoreUrgentExpiring 报告池内是否存在比粘性账号 uid 更紧急的快过期健康账号。
// 用于防止长会话粘性锁定在无快过期积分（或到期较晚）的账号上，导致即将过期的积分无法被优先消耗。
// 当该模型已有已实测免费的可用账号（tier 0）时返回 false，避免为消耗快过期积分而放弃免费额度。
func (p *Pool) HasMoreUrgentExpiring(uid, reqModel, realm, owner string) bool {
	if p == nil || uid == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := time.Now()
	var cands []*entry
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if !IsOwnerMatch(e.a.OwnerValue(), owner) {
			continue
		}
		isHealthy := e.healthy(now)
		if reqModel != "" {
			isHealthy = e.healthyForModel(now, reqModel)
		}
		if !isHealthy || p.inFlightFull(e) {
			continue
		}
		if reqModel != "" {
			if mc, ok := e.modelCostOf(reqModel, now); ok && mc.CostPer1k <= 0 {
				return false // 有实测免费账号，不抢占快过期账号
			}
		}
		cands = append(cands, e)
	}
	urgent, ok := filterExpiringCohort(cands)
	if !ok {
		return false
	}
	for _, e := range urgent {
		if e.a.UID == uid {
			return false
		}
	}
	return true
}

// expiringWeight 快过期积分占比的权重系数（三因子之一，issue:积分过期）。
// 提高到 50.0：确保有即将过期积分的账号获得最高级优先调度权，绝对优先消耗快过期积分，
// 防止到期失效浪费。
const expiringWeight = 50.0

// pickWeighted 三因子加权随机（claude-api selectWeightedRandom 参考口径）：
//
//		weight = credits 比例 × 10 + 快过期积分占比 × expiringWeight + idleWeight
//
//	  - credits 比例 = 该号 credits / 全集最大 credits（避免量纲爆炸；全集口径：
//	    tier 过滤前的全部 healthy 候选，与截断排序共享基准——见 weighted 预计算注释）
//	  - 快过期积分占比 = creditsExpiring/credits（×8，issue:积分过期）
//	  - idleWeight = min(距 lastUsed 小时数 × idleWeightPerHour, idleWeightMax)；从未使用给满分
//
// credits 全 0 时仍按 idle+expiring 加权（不退化均匀随机）。
// 权重为浮点，用 int64 定点（×1e6）抽签可保持确定性随机源注入（randInt64N 语义不变）。
// 随机源优先用 p.randInt64N（仅供测试注入确定性），nil 时回退 math/rand/v2 全局源。
// 候选携带调用方预计算的权重（weighted.w，maxCredits/now 均已按全集口径算好），
// 本函数**不再调用 weightOf**——单次 pick 内每个候选的权重只算一次，预计算与抽签
// 共用同一数值（旧实现在 eligible 子集上用子集 maxCredits 重算第二遍，两次口径
// 分裂：全集最大 credits 号被 minPickGap 挤出后，子集内 credits 比例整体膨胀）。
func (p *Pool) pickWeighted(cands []weighted) *entry {
	const scale = 1_000_000 // 定点放大：int64 累加权重大整数抽签
	weights := make([]int64, len(cands))
	var total int64
	for i, c := range cands {
		// 四舍五入并保底权重 ≥1：向零截断会让 w<1/scale 的低权重号权重归零，
		// 彻底失去被抽中机会（候选少时加剧选号集中，惊群测试的放大因子之一）。
		// 保底 ≥1 同时保证 total ≥ len(cands) > 0（抽签分支无需 total<=0 兜底）。
		wi := int64(c.w*scale + 0.5)
		if wi < 1 {
			wi = 1
		}
		weights[i] = wi
		total += wi
	}
	rnd := rand.Int64N
	if p.randInt64N != nil {
		rnd = p.randInt64N
	}
	r := rnd(total)
	var acc int64
	for i := range cands {
		acc += weights[i]
		if r < acc {
			return cands[i].e
		}
	}
	return cands[len(cands)-1].e
}

// weightEpsilon 等权重判定的浮点容差：权重公式微调后权重不再位级相等，
// 精确相等比较会让等权重洗牌静默失效、回到字典序截断饿死问题。
const weightEpsilon = 1e-9

// weightOf 计算单个账号的三因子权重。单次 pick 内对每个候选只调用一次
// （预计算存入 weighted.w，sort 比较器与 pickWeighted 均读缓存不重算）。
func (p *Pool) weightOf(e *entry, maxCredits int64, now time.Time) float64 {
	if p.weightOfHook != nil {
		p.weightOfHook() // DeptestOnly 观测：验证单次 pick 只算一次
	}
	if p.weightOfMaxHook != nil {
		p.weightOfMaxHook(maxCredits) // DeptestOnly 观测：验证全集口径
	}
	w := 1.0
	// 1. credits 比例 ×10（会计入 mid-credit 锚点，避免全员 0 时 credits 项为 0）。
	if maxCredits > 0 {
		w += float64(e.credits) / float64(maxCredits) * 10
	}
	// 1b. 快过期积分加成（issue:积分过期）：官方活动赠送的奖励积分按批过期，
	// 不用就作废。creditsExpiring 占总量比例越高，越应优先被消耗——把"快过期
	// 占比"作为一个独立的强权重项（×expiringWeight），让快过期积分多的号优先选。
	// 与成本分层（costTier 优先免费）正交：那是按"实测扣费"分层，这是按"过期紧迫度"。
	if e.credits > 0 && e.creditsExpiring > 0 {
		w += float64(e.creditsExpiring) / float64(e.credits) * expiringWeight
	}
	// 2. 闲置补偿。
	if e.lastUsed.IsZero() {
		w += p.idleWeightMax // 从未使用 → 满分
	} else {
		hours := now.Sub(e.lastUsed).Hours()
		idleW := hours * p.idleWeightPerHour
		if idleW > p.idleWeightMax {
			idleW = p.idleWeightMax
		}
		if idleW < 0 {
			idleW = 0 // lastUsed 在未来（时钟回拨）时钳 0
		}
		w += idleW
	}
	// （原第 3 因子「成功率 EMA ×3」已删，success-ema-review §4：双饱和计数器对
	// 真实成功率不敏感、成熟池退化为与默认值重合的常数 1.5、失败侧与熔断器
	// 100% 同源——机制名存实亡且冗余，删除后 weightOf 为三因子。）
	return w
}
