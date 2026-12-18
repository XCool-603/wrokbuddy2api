// model_route.go 虚拟模型路由组、免费模型池自动发现与模型级故障熔断器。
package server

import (
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ModelCircuitBreaker 模型级轻量级熔断器：跟踪每个具体模型的连续故障次数与冷却状态。
// 当某个模型在所有账号上连续报错（如 429 频控、11102 无此模型、5xx 服务故障）达到阈值时，
// 自动进入短暂熔断冷却（例如 30s~60s），路由池自动避开该模型并快速故障转移至下一候选模型。
type ModelCircuitBreaker struct {
	mu       sync.RWMutex
	failures map[string]int       // model -> 连续失败次数
	cooling  map[string]time.Time // model -> 熔断冷却到期时间
}

// NewModelCircuitBreaker 创建模型熔断器实例。
func NewModelCircuitBreaker() *ModelCircuitBreaker {
	return &ModelCircuitBreaker{
		failures: make(map[string]int),
		cooling:  make(map[string]time.Time),
	}
}

// IsCooling 报告指定模型当前是否正处于熔断冷却中。
func (b *ModelCircuitBreaker) IsCooling(model string) bool {
	if b == nil {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	until, ok := b.cooling[model]
	if !ok {
		return false
	}
	return time.Now().Before(until)
}

// NoteFailure 记录一次模型级故障。连续失败达阈值（2次）后自动触发熔断。
func (b *ModelCircuitBreaker) NoteFailure(model string, cooldown time.Duration) {
	if b == nil || model == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures[model]++
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	if b.failures[model] >= 2 {
		b.cooling[model] = time.Now().Add(cooldown)
		log.Printf("WARN: [circuit-breaker] model %s reached %d failures, entering cooling for %v", model, b.failures[model], cooldown)
	}
}

// Trip 立即强制使模型进入熔断冷却（例如收到确切的 11102 该后端无此模型，或严重 429 时）。
func (b *ModelCircuitBreaker) Trip(model string, cooldown time.Duration) {
	if b == nil || model == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures[model] = 3
	if cooldown <= 0 {
		cooldown = 60 * time.Second
	}
	b.cooling[model] = time.Now().Add(cooldown)
	log.Printf("WARN: [circuit-breaker] model %s tripped into cooling for %v", model, cooldown)
}

// NoteSuccess 成功完成一次请求，清空该模型的失败计数与冷却状态。
func (b *ModelCircuitBreaker) NoteSuccess(model string) {
	if b == nil || model == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.failures, model)
	delete(b.cooling, model)
}

// IsFreeCredits 报告 credits 字段是否表示完全免费（0 算力 / 0 积分消耗）。
func IsFreeCredits(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, "credits")
	s = strings.TrimSuffix(s, "credit")
	s = strings.TrimPrefix(s, "x")
	s = strings.TrimSpace(s)
	switch s {
	case "0", "0.0", "0.00", "0.000", "free", "免费":
		return true
	}
	if val, err := strconv.ParseFloat(s, 64); err == nil {
		return val <= 0.00001
	}
	return false
}

// IsFreeRouteAlias 报告给定的模型名是否属于内置的免费模型路由别名。
func IsFreeRouteAlias(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch lower {
	case "auto-free", "free", "free-models", "free-pool", "auto_free", "free_model", "free-tier", "免费", "免费模型":
		return true
	}
	return false
}

// GetFreeModelCandidates 汇总所有可用的免费模型候选列表，并按健康度排序。
func (h *Handler) GetFreeModelCandidates() []string {
	var poolList []string

	// 1. 优先读取显式配置的免费模型列表
	if h != nil && len(h.cfg.FreeModels) > 0 {
		for _, m := range h.cfg.FreeModels {
			if !h.isPaidModelOverride(m) {
				poolList = append(poolList, m)
			}
		}
	}
	if h != nil && h.cfg.ModelRoutes != nil {
		if configured, ok := h.cfg.ModelRoutes["auto-free"]; ok && len(configured) > 0 {
			for _, m := range configured {
				if !h.isPaidModelOverride(m) {
					poolList = append(poolList, m)
				}
			}
		}
		if configured, ok := h.cfg.ModelRoutes["free"]; ok && len(configured) > 0 {
			for _, m := range configured {
				if !h.isPaidModelOverride(m) {
					poolList = append(poolList, m)
				}
			}
		}
	}

	// 2. 从动态拉取的上游模型中，自动提取所有真实 0 算力免费模型（自动剔除已知或实测扣费的模型）
	if h != nil {
		dynamicCN := h.fetchDynamicModels()
		cnPaidInCatalog := make(map[string]bool)
		for _, mi := range dynamicCN {
			if IsFreeCredits(mi.Credits) && !h.isPaidModelOverride("cn:"+mi.ID) {
				poolList = append(poolList, "cn:"+mi.ID)
			} else if mi.Credits != "" && !IsFreeCredits(mi.Credits) {
				cnPaidInCatalog[strings.ToLower(mi.ID)] = true
			}
		}
		globalPaidInCatalog := make(map[string]bool)
		if h.cfg.GlobalEnabled && h.cfg.Upstream != nil {
			_, globalAccount := h.fetchGlobalModels()
			if globalAccount != nil {
				globalInfos := h.cfg.Upstream.FetchGlobalModelInfos(globalAccount)
				for _, mi := range globalInfos {
					if IsFreeCredits(mi.Credits) && !h.isPaidModelOverride("global:"+mi.ID) {
						poolList = append(poolList, "global:"+mi.ID)
					} else if mi.Credits != "" && !IsFreeCredits(mi.Credits) {
						globalPaidInCatalog[strings.ToLower(mi.ID)] = true
					}
				}
			}
		}
		// 如果本地配置或默认列表中的候选已在实时目录明确标价收费，直接过滤剔除
		if len(cnPaidInCatalog) > 0 || len(globalPaidInCatalog) > 0 {
			filteredPool := make([]string, 0, len(poolList))
			for _, m := range poolList {
				r, b := resolveModel(m)
				lb := strings.ToLower(strings.TrimSpace(b))
				if r == "global" && globalPaidInCatalog[lb] {
					continue
				}
				if r == "cn" && cnPaidInCatalog[lb] {
					continue
				}
				filteredPool = append(filteredPool, m)
			}
			poolList = filteredPool
		}
	}

	// 3. 兜底内置真实 0 算力免费模型（优先实时真免费模型；绝不纳入已调价收费的 deepseek-v4.1-flash-sg 与 CN 收费模型）
	builtinDefaults := []string{
		"global:deepseek-v4.1-flash",
		"global:hy4flash-free",
		"cn:hy4flash-free",
		"global:quick-answer",
		"global:hy4free",
		"cn:hy4free",
		"global:hy3",
		"cn:hy3",
	}
	for _, m := range builtinDefaults {
		if !h.isPaidModelOverride(m) {
			poolList = append(poolList, m)
		}
	}

	// 4. 去重并清洗
	seen := make(map[string]bool)
	var deduped []string
	for _, m := range poolList {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		deduped = append(deduped, m)
	}

	// 5. 按照「健康优先、可用优先、避开熔断」动态分级排序
	result := h.SortCandidatesByHealth(deduped)
	if len(result) == 0 {
		return builtinDefaults
	}
	return result
}

// SortCandidatesByHealth 对候选模型列表按照「当前有健康在线账号 > 备用无熔断 > 处于熔断冷却」动态分级排序。
func (h *Handler) SortCandidatesByHealth(candidates []string) []string {
	var healthyActive []string
	var backupNormal []string
	var coolingModels []string

	seen := make(map[string]bool)
	for _, m := range candidates {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true

		// 若该模型当前正在熔断冷却中，移至末尾
		if h != nil && h.modelBreaker != nil && h.modelBreaker.IsCooling(m) {
			coolingModels = append(coolingModels, m)
			continue
		}

		// 检查当前账号池是否有支持此模型的在线健康账号
		realm, bare := resolveModel(m)
		hasAccount := false
		if h != nil && h.cfg.Pool != nil {
			uids := h.cfg.Pool.AvailableUIDsForModelRealm(bare, realm)
			if len(uids) > 0 {
				hasAccount = true
			}
		}

		if hasAccount {
			healthyActive = append(healthyActive, m)
		} else {
			backupNormal = append(backupNormal, m)
		}
	}

	result := make([]string, 0, len(candidates))
	result = append(result, healthyActive...)
	result = append(result, backupNormal...)
	result = append(result, coolingModels...)
	return result
}

// canCandidateCrossFailover 报告 candidate model 是否允许在主域无健康账号时跨域补位。
func (h *Handler) canCandidateCrossFailover(candModel, origModel, realm, bareModel string, totalInRealm int) bool {
	if realm == "cn" && strings.HasPrefix(strings.ToLower(bareModel), "hy4flash-exp") {
		return false // CN 实验免费变体仅 CN 存在，避免无效路由到 global 撞 11102
	}
	hasExplicitPrefix := strings.HasPrefix(origModel, "cn:") || strings.HasPrefix(origModel, "global:")
	if strings.HasPrefix(candModel, "cn:") || strings.HasPrefix(candModel, "global:") {
		hasExplicitPrefix = true
	}
	otherRealm := "global"
	if realm == "global" {
		otherRealm = "cn"
	}
	// 白嫖严格域隔离：免费候选模型（尤其是 global:deepseek-v4.1-flash）在对端域非免费或已实测收费时，严禁跨域补位烧付费积分
	if hasExplicitPrefix && h != nil && (IsFreeRouteAlias(origModel) || h.isFreeTierModel(realm, bareModel, candModel)) {
		otherFull := otherRealm + ":" + bareModel
		if h.isPaidModelOverride(otherFull) || !h.isFreeTierModel(otherRealm, bareModel, otherFull) {
			return false
		}
	}
	return !hasExplicitPrefix || totalInRealm > 0
}

// hasHealthyForCandidate 报告单个候选模型（含其允许的跨域补位）当前在池中是否有健康可用账号。
func (h *Handler) hasHealthyForCandidate(candModel, origModel, owner string) bool {
	if h == nil || h.cfg.Pool == nil {
		return false
	}
	realm, bare := resolveModel(candModel)
	if h.cfg.Pool.HasHealthyForModelRealmAndOwner(bare, realm, owner) {
		return true
	}
	totalInRealm, _, _, _, _ := h.cfg.Pool.CountsDetailedForRealm(realm)
	if h.canCandidateCrossFailover(candModel, origModel, realm, bare, totalInRealm) {
		otherRealm := "global"
		if realm == "global" {
			otherRealm = "cn"
		}
		if h.cfg.Pool.HasHealthyForModelRealmAndOwner(bare, otherRealm, owner) {
			return true
		}
	}
	return false
}

// hasHealthyCandidateAfter 报告 candidates[afterIdx+1:] 中是否存在未熔断且当前有健康账号的备用模型。
func (h *Handler) hasHealthyCandidateAfter(candidates []string, afterIdx int, origModel, owner string) bool {
	if h == nil || h.cfg.Pool == nil {
		return false
	}
	for j := afterIdx + 1; j < len(candidates); j++ {
		m := candidates[j]
		if h.modelBreaker != nil && h.modelBreaker.IsCooling(m) {
			continue
		}
		if h.hasHealthyForCandidate(m, origModel, owner) {
			return true
		}
	}
	return false
}

// ResolveHunyuanFreeCandidates 解析混元等免费模型的跨域同名等价候选列表。
func (h *Handler) ResolveHunyuanFreeCandidates(model string) []string {
	clean := strings.ToLower(strings.TrimSpace(model))
	clean = strings.TrimPrefix(clean, "global:")
	clean = strings.TrimPrefix(clean, "cn:")
	switch clean {
	case "hy4free", "hy4-free", "hunyuan-free", "hunyuan4-free", "hy4", "hy4free-preview":
		var totalGL, totalCN int
		if h != nil && h.cfg.Pool != nil {
			totalGL, _, _, _, _ = h.cfg.Pool.CountsDetailedForRealm("global")
			totalCN, _, _, _, _ = h.cfg.Pool.CountsDetailedForRealm("cn")
		}
		var base []string
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "cn:") {
			if totalCN > 0 || totalGL == 0 {
				base = append(base, "cn:hy4free", "cn:hy4flash-exp1", "cn:hy4flash-exp2", "cn:hy4flash-exp3", "cn:hy4flash-exp4")
			}
			if totalGL > 0 {
				base = append(base, "global:hy4free")
			}
		} else {
			if totalGL > 0 || totalCN == 0 {
				base = append(base, "global:hy4free")
			}
			if totalCN > 0 {
				base = append(base, "cn:hy4free", "cn:hy4flash-exp1", "cn:hy4flash-exp2", "cn:hy4flash-exp3", "cn:hy4flash-exp4")
			}
		}
		return h.SortCandidatesByHealth(base)
	case "hy3free", "hy3-free", "hunyuan3-free":
		base := []string{
			"global:hy3",
			"cn:hy3",
			"global:hy3-preview",
			"cn:hy3-preview",
			"hy3",
		}
		return h.SortCandidatesByHealth(base)
	}
	return nil
}

// GetPaidFallbackCandidates 返回低倍率付费/国内兜底候选模型列表（仅当全部免费模型均不可用时才使用）。
func (h *Handler) GetPaidFallbackCandidates() []string {
	defaults := []string{
		"global:hy4flash",
		"cn:hy4flash",
		"cn:hunyuan-2.0-thinking",
		"global:gpt-6-luna",
		"global:glm-5.3-flash",
		"cn:glm-5.3-flash",
		"global:minimax-m3.1-flash",
		"cn:minimax-m3.1-flash",
		"global:deepseek-v4.1-flash-sg",
		"cn:deepseek-v4.1-flash",
		"cn:hy4std",
		"global:hy4std",
	}
	return h.SortCandidatesByHealth(defaults)
}

func (h *Handler) partitionCandidatesByHealth(candidates []string) (healthy []string, rest []string) {
	seen := make(map[string]bool)
	for _, m := range candidates {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		if h != nil && h.modelBreaker != nil && h.modelBreaker.IsCooling(m) {
			rest = append(rest, m)
			continue
		}
		realm, bare := resolveModel(m)
		hasAccount := false
		if h != nil && h.cfg.Pool != nil {
			uids := h.cfg.Pool.AvailableUIDsForModelRealm(bare, realm)
			if len(uids) > 0 {
				hasAccount = true
			}
		}
		if hasAccount {
			healthy = append(healthy, m)
		} else {
			rest = append(rest, m)
		}
	}
	return healthy, rest
}

// combineFreeAndPaidCandidates 严格按「健康免费 -> 健康付费/国内兜底 -> 冷却免费 -> 冷却付费」排序，
// 确保只要还有任何一个免费模型可用就绝对先白嫖；只有全部免费模型都不可用时，才自动回落到收费和国内路线。
func (h *Handler) combineFreeAndPaidCandidates(freeCands, paidCands []string) []string {
	freeHealthy, freeRest := h.partitionCandidatesByHealth(freeCands)
	paidHealthy, paidRest := h.partitionCandidatesByHealth(paidCands)
	ordered := make([]string, 0, len(freeCands)+len(paidCands))
	ordered = append(ordered, freeHealthy...)
	ordered = append(ordered, paidHealthy...)
	ordered = append(ordered, freeRest...)
	ordered = append(ordered, paidRest...)
	seen := make(map[string]bool, len(ordered))
	deduped := make([]string, 0, len(ordered))
	for _, m := range ordered {
		if m != "" && !seen[m] {
			seen[m] = true
			deduped = append(deduped, m)
		}
	}
	return deduped
}

// ResolveModelCandidates 解析客户端请求的模型名，若命中路由组或别名列表，返回有序的候选模型切片。
func (h *Handler) ResolveModelCandidates(model string) []string {
	clean := strings.TrimSpace(model)
	lowerClean := strings.ToLower(clean)
	if clean == "" && (h == nil || !h.cfg.AutoFreeEnabled) {
		return []string{"deepseek-v4.1-flash"}
	}

	// 1. 命中内置免费模型别名，或启用 AutoFree 时的通用 auto/default-model/空模型 ->
	//    免费模型全部优先；只有免费都不可用时才回落低倍率收费与国内路线。
	if IsFreeRouteAlias(clean) || (h != nil && h.cfg.AutoFreeEnabled && (lowerClean == "" || lowerClean == "auto" || lowerClean == "default-model")) {
		return h.combineFreeAndPaidCandidates(h.GetFreeModelCandidates(), h.GetPaidFallbackCandidates())
	}

	// 1.5 命中混元专属免费模型别名 -> 返回带跨域健康排序的混元候选池
	if hyCands := h.ResolveHunyuanFreeCandidates(clean); len(hyCands) > 0 {
		return hyCands
	}

	// 2. 命中用户在 ModelRoutes 中自定义的路由组
	if h != nil && h.cfg.ModelRoutes != nil {
		if list, ok := h.cfg.ModelRoutes[clean]; ok && len(list) > 0 {
			return h.SortCandidatesByHealth(list)
		}
		if list, ok := h.cfg.ModelRoutes[strings.ToLower(clean)]; ok && len(list) > 0 {
			return h.SortCandidatesByHealth(list)
		}
	}

	// 3. 检查 ModelAliases 是否配置了逗号分隔的多模型故障转移列表（如 "my-free": "m1,m2,m3"）
	if h != nil && h.cfg.ModelAliases != nil {
		var targetStr string
		if t, ok := h.cfg.ModelAliases[clean]; ok && t != "" {
			targetStr = t
		} else if t, ok := h.cfg.ModelAliases[strings.ToLower(clean)]; ok && t != "" {
			targetStr = t
		}
		if targetStr != "" {
			if strings.Contains(targetStr, ",") {
				parts := strings.Split(targetStr, ",")
				var res []string
				for _, p := range parts {
					p = strings.TrimSpace(p)
					if p != "" {
						res = append(res, p)
					}
				}
				if len(res) > 0 {
					return h.SortCandidatesByHealth(res)
				}
			} else if IsFreeRouteAlias(targetStr) {
				return h.GetFreeModelCandidates()
			} else if hyCands := h.ResolveHunyuanFreeCandidates(targetStr); len(hyCands) > 0 {
				return hyCands
			}
		}
	}

	// 4. 普通单模型别名解析与跨域自动补位
	realm, bare := h.resolveModelWithAliases(clean)
	if bare == "auto" || bare == "default-model" || bare == "" {
		bare = "deepseek-v4.1-flash"
	}
	full := bare
	if realm != "" {
		full = realm + ":" + bare
	}

	// 裸模型 deepseek-v4.1-flash：国际版免费 x0.00，国内版 & -sg 收费 x0.11
	// 若国际版免费可用先走国际版免费；若不可用才降级到 -sg / 国内收费路线（按过期时间优先消耗）。
	if !strings.HasPrefix(lowerClean, "cn:") && !strings.HasPrefix(lowerClean, "global:") && bare == "deepseek-v4.1-flash" {
		if h != nil && h.isConcreteModelFree("global", bare, "global:"+bare) {
			return h.combineFreeAndPaidCandidates(
				[]string{"global:deepseek-v4.1-flash"},
				[]string{"global:deepseek-v4.1-flash-sg", "cn:deepseek-v4.1-flash"},
			)
		}
	}

	var cands []string
	// 若客户端传裸名（如 deepseek-v4.1-flash，未显式带 cn: 前缀），且该模型在国内版收费而国际版免费，
	// 当池中有可用国际版账号时，优先走免费域 global，避免一上来就烧国内版收费积分。
	if !strings.HasPrefix(strings.ToLower(clean), "cn:") && realm == "cn" &&
		isBuiltinPaidModelOverrideForRealm("cn", bare) &&
		h != nil && h.isConcreteModelFree("global", bare, "global:"+bare) && h.cfg.Pool != nil {
		totalGL, _, _, _, _ := h.cfg.Pool.CountsDetailedForRealm("global")
		if totalGL > 0 {
			cands = append(cands, "global:"+bare)
		}
	}
	cands = append(cands, full)

	// 若请求带明确域前缀且该域在池中有账号配置，当该域故障或全死时，按规则决定是否跨区补位
	if h != nil && h.cfg.Pool != nil {
		totalInRealm, _, _, _, _ := h.cfg.Pool.CountsDetailedForRealm(realm)
		if totalInRealm > 0 {
			if realm == "global" && !strings.HasSuffix(strings.ToLower(bare), "-sg") && !h.isFreeTierModel("global", bare, full) {
				cands = append(cands, "cn:"+bare, bare)
			} else if realm == "cn" && strings.HasPrefix(clean, "cn:") {
				cands = append(cands, "global:"+bare, bare)
			}
		}
	}

	return h.SortCandidatesByHealth(cands)
}
