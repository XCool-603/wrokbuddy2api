package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"workbuddy2api/internal/usermgr"
)

func normalizePaidCheckRealmAndBare(modelID string) (realm string, bare string, hasExplicit bool) {
	clean := strings.ToLower(strings.TrimSpace(modelID))
	if clean == "" {
		return "", "", false
	}
	if strings.HasPrefix(clean, "global:") {
		return "global", strings.TrimPrefix(clean, "global:"), true
	}
	if strings.HasPrefix(clean, "cn:") {
		return "cn", strings.TrimPrefix(clean, "cn:"), true
	}
	if strings.HasSuffix(clean, "-sg") {
		return "global", clean, false
	}
	return "cn", clean, false
}

// isBuiltinPaidModelOverrideForRealm 按接入域(cn/global)区分判定模型是否已调价收费：
// 国际版 (global) 非 -sg 的 deepseek-v4.1-flash 现为官方 0 算力免费模型；
// 国际版 SG 节点 deepseek-v4.1-flash-sg（自 2026-12-17 起调价为 x0.11）、国内版 (cn) 及未指定前缀的
// deepseek-v4.1-flash、deepseek-v4-flash、glm-4-flash 等均为收费模型。
func isBuiltinPaidModelOverrideForRealm(realm, bareModel string) bool {
	r := strings.ToLower(strings.TrimSpace(realm))
	b := strings.ToLower(strings.TrimSpace(stripModelRealmPrefix(bareModel)))
	if b == "" {
		return false
	}
	if b == "deepseek-v4.1-flash-sg" {
		return true
	}
	if r == "global" {
		return false
	}
	switch b {
	case "deepseek-v4.1-flash", "deepseek-v4-flash",
		"deepseek-chat", "deepseek-reasoner", "glm-4-flash":
		return true
	}
	return false
}

// isBuiltinPaidModelOverride 识别上游目录虽仍可能误标为 x0.00 或历史曾免费、
// 但当前域已调整为收费的模型（如 cn:deepseek-v4.1-flash、glm-4-flash 等），防止误归为免费模型。
func isBuiltinPaidModelOverride(modelID string) bool {
	realm, bare, _ := normalizePaidCheckRealmAndBare(modelID)
	return isBuiltinPaidModelOverrideForRealm(realm, bare)
}

func (h *Handler) paidModelsFilePath() string {
	if h == nil || strings.TrimSpace(h.cfg.StateFile) == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(h.cfg.StateFile), "paid_models.json")
}

func (h *Handler) loadObservedPaidModels() {
	if h == nil {
		return
	}
	p := h.paidModelsFilePath()
	if p == "" {
		return
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	h.paidMu.Lock()
	if h.observedPaidModels == nil {
		h.observedPaidModels = make(map[string]bool)
	}
	for _, m := range list {
		clean := strings.ToLower(strings.TrimSpace(m))
		if clean != "" {
			h.observedPaidModels[clean] = true
		}
	}
	h.paidMu.Unlock()
}

// markObservedPaidModel 记录运行时实测扣费的模型，自动从免费模型池与免费白名单中降级剔除。
func (h *Handler) markObservedPaidModel(realm, bareModel, reqModel string, credit float64) {
	if h == nil {
		return
	}
	keys := make([]string, 0, 3)
	cleanBare := strings.ToLower(strings.TrimSpace(bareModel))
	cleanRealm := strings.ToLower(strings.TrimSpace(realm))
	cleanReq := strings.ToLower(strings.TrimSpace(reqModel))
	if cleanBare != "" {
		if cleanRealm != "" {
			keys = append(keys, cleanRealm+":"+cleanBare)
		} else {
			keys = append(keys, cleanBare)
		}
	}
	if cleanReq != "" && !IsFreeRouteAlias(cleanReq) && (cleanRealm == "" || strings.Contains(cleanReq, ":")) {
		keys = append(keys, cleanReq)
	}
	if len(keys) == 0 {
		return
	}

	added := false
	h.paidMu.Lock()
	if h.observedPaidModels == nil {
		h.observedPaidModels = make(map[string]bool)
	}
	for _, k := range keys {
		if !h.observedPaidModels[k] {
			h.observedPaidModels[k] = true
			added = true
		}
	}
	var snapshot []string
	if added {
		snapshot = make([]string, 0, len(h.observedPaidModels))
		for k := range h.observedPaidModels {
			snapshot = append(snapshot, k)
		}
	}
	h.paidMu.Unlock()

	if added {
		log.Printf("WARN: [smart-free-guard] 检测到模型 %s (req=%s) 实际扣费 credit=%.4f（未触发免费额度上限），自动降级为收费模型", bareModel, reqModel, credit)
		if fp := h.paidModelsFilePath(); fp != "" {
			_ = os.MkdirAll(filepath.Dir(fp), 0755)
			if raw, err := json.MarshalIndent(snapshot, "", "  "); err == nil {
				_ = os.WriteFile(fp, raw, 0600)
			}
		}
	}
}

// isPaidModelOverride 判断给定模型是否属于内置收费覆盖表或实测已扣费的降级模型（按 realm 隔离，避免 cn 扣费误伤 global 免费）。
func (h *Handler) isPaidModelOverride(modelID string) bool {
	clean := strings.ToLower(strings.TrimSpace(modelID))
	if clean == "" {
		return false
	}
	realm, bare, hasExplicit := normalizePaidCheckRealmAndBare(clean)
	if isBuiltinPaidModelOverrideForRealm(realm, bare) {
		return true
	}
	if h == nil {
		return false
	}
	h.paidMu.RLock()
	defer h.paidMu.RUnlock()
	if h.observedPaidModels == nil {
		return false
	}
	if h.observedPaidModels[clean] || h.observedPaidModels[realm+":"+bare] {
		return true
	}
	if !hasExplicit {
		return h.observedPaidModels[bare]
	}
	return false
}

// requestUser 从请求上下文中读取认证后的用户对象；主全局 APIKey 或未启用多用户时返回 nil。
func requestUser(r *http.Request) *usermgr.User {
	if r == nil {
		return nil
	}
	u, _ := r.Context().Value(userContextKey).(*usermgr.User)
	return u
}

// effectiveReqOwner 计算当前请求允许访问的账号池 owner 过滤条件。
// 管理员及明确开启 AllowSharedPool 的用户返回空字符串（可用全局/共享账号池），
// 其余普通用户严格绑定各自私有账号。
func effectiveReqOwner(r *http.Request) string {
	u := requestUser(r)
	if u == nil || u.Role == usermgr.RoleAdmin || u.AllowSharedPool {
		return ""
	}
	return u.ID + "|" + u.Username
}

// effectiveVideoReqOwner 计算视频端点账号池 owner 过滤条件，保持非共享用户的 u.ID 语义兼容。
func effectiveVideoReqOwner(r *http.Request) string {
	u := requestUser(r)
	if u == nil || u.Role == usermgr.RoleAdmin || u.AllowSharedPool {
		return ""
	}
	return u.ID
}

// isBuiltinZeroCreditModelForRealm 按域识别官方明确 0 算力（x0.00）的内置免费模型：
// 混元免费系列两域均免费；deepseek-v4.1-flash（非 -sg）与 quick-answer 仅国际版 (global) 免费。
func isBuiltinZeroCreditModelForRealm(realm, modelID string) bool {
	r := strings.ToLower(strings.TrimSpace(realm))
	s := strings.ToLower(strings.TrimSpace(stripModelRealmPrefix(modelID)))
	switch s {
	case "hy4flash-free",
		"hy4free", "hy4-free", "hunyuan-free", "hunyuan4-free", "hy4", "hy4free-preview",
		"hy3", "hy3free", "hy3-free", "hunyuan3-free", "hy3-preview",
		"hy4flash-exp1", "hy4flash-exp2", "hy4flash-exp3", "hy4flash-exp4":
		return true
	case "deepseek-v4.1-flash", "quick-answer":
		return r == "global"
	}
	return false
}

// isBuiltinZeroCreditModel 识别官方明确 0 算力（x0.00）的内置免费模型与混元免费别名。
func isBuiltinZeroCreditModel(modelID string) bool {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	if strings.HasPrefix(lower, "global:") {
		return isBuiltinZeroCreditModelForRealm("global", strings.TrimPrefix(lower, "global:"))
	}
	if strings.HasPrefix(lower, "cn:") {
		return isBuiltinZeroCreditModelForRealm("cn", strings.TrimPrefix(lower, "cn:"))
	}
	if strings.HasSuffix(lower, "-sg") {
		return isBuiltinZeroCreditModelForRealm("global", lower)
	}
	return isBuiltinZeroCreditModelForRealm("", lower)
}

// isConcreteModelFree 判断单个实体模型是否确认为 0 算力免费模型（读本地已知清单与已缓存目录，不发起外部请求）。
func (h *Handler) isConcreteModelFree(realm, bareModel, rawModel string) bool {
	checkRealm := strings.ToLower(strings.TrimSpace(realm))
	if checkRealm == "" {
		checkRealm, _, _ = normalizePaidCheckRealmAndBare(rawModel)
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(bareModel)), "-sg") && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawModel)), "cn:") {
		checkRealm = "global"
	}
	if h != nil && (h.isPaidModelOverride(checkRealm+":"+bareModel) || (strings.Contains(rawModel, ":") && h.isPaidModelOverride(rawModel))) {
		return false
	}
	if h != nil && strings.TrimSpace(bareModel) != "" {
		if checkRealm == "global" && h.cfg.Upstream != nil {
			for _, mi := range h.cfg.Upstream.GlobalModelInfosSnapshot() {
				if strings.EqualFold(mi.ID, bareModel) && mi.Credits != "" {
					return IsFreeCredits(mi.Credits)
				}
			}
		}
		if checkRealm == "cn" {
			dynamicModelsCache.RLock()
			cached := dynamicModelsCache.ids
			dynamicModelsCache.RUnlock()
			for _, mi := range cached {
				if strings.EqualFold(mi.ID, bareModel) && mi.Credits != "" {
					return IsFreeCredits(mi.Credits)
				}
			}
		}
	}
	if isBuiltinPaidModelOverrideForRealm(checkRealm, bareModel) {
		return false
	}
	if isBuiltinZeroCreditModelForRealm(checkRealm, bareModel) {
		return true
	}
	if h == nil {
		return false
	}
	cleanBare := strings.TrimSpace(bareModel)
	if cleanBare == "" {
		return false
	}

	if (checkRealm == "" || checkRealm == "global") && h.cfg.Upstream != nil {
		for _, mi := range h.cfg.Upstream.GlobalModelInfosSnapshot() {
			if strings.EqualFold(mi.ID, cleanBare) && IsFreeCredits(mi.Credits) {
				return true
			}
		}
	}
	if checkRealm == "" || checkRealm == "cn" {
		dynamicModelsCache.RLock()
		cached := dynamicModelsCache.ids
		dynamicModelsCache.RUnlock()
		for _, mi := range cached {
			if strings.EqualFold(mi.ID, cleanBare) && IsFreeCredits(mi.Credits) {
				return true
			}
		}
	}
	return false
}

func stripModelRealmPrefix(modelID string) string {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	for _, prefix := range []string{"global:", "cn:"} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(modelID)[len(prefix):]
		}
	}
	return strings.TrimSpace(modelID)
}

func matchesAllowedModelPattern(pattern, candidate string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	c := strings.ToLower(strings.TrimSpace(candidate))
	if p == "" || c == "" {
		return false
	}
	if p == "*" {
		return true
	}

	hasRealmPrefix := strings.Contains(p, ":")
	if strings.HasSuffix(p, "*") {
		prefix := strings.TrimSuffix(p, "*")
		if strings.HasPrefix(c, prefix) {
			return true
		}
		if !hasRealmPrefix {
			return strings.HasPrefix(strings.ToLower(stripModelRealmPrefix(c)), prefix)
		}
		return false
	}

	if p == c {
		return true
	}
	if !hasRealmPrefix {
		return strings.EqualFold(stripModelRealmPrefix(c), p)
	}
	return false
}

func matchesAllowedModelList(allowed []string, candidate string) bool {
	for _, pat := range allowed {
		if matchesAllowedModelPattern(pat, candidate) {
			return true
		}
	}
	return false
}

func isDshVirtualModel(rawModel, bareModel string) bool {
	return strings.EqualFold(bareModel, "dsh") ||
		strings.EqualFold(strings.TrimSpace(rawModel), "dsh") ||
		strings.EqualFold(bareModel, "deepseek-harness") ||
		strings.EqualFold(strings.TrimSpace(rawModel), "deepseek-harness")
}

// isConcreteCandidateAllowedForUser 校验具体路由候选模型是否允许该用户调用。
func (h *Handler) isConcreteCandidateAllowedForUser(u *usermgr.User, candidate string) bool {
	if u == nil || !u.IsModelRestricted() {
		return true
	}
	clean := strings.TrimSpace(candidate)
	if clean == "" {
		return false
	}
	if matchesAllowedModelList(u.AllowedModels, clean) {
		return true
	}
	if !u.IsFreeImplicitlyAllowed() {
		return false
	}
	realm, bare := resolveModel(clean)
	if isDshVirtualModel(clean, bare) || isVideoModel(clean) || isVideoModel(bare) || isImageModel(clean) || isImageModel(bare) {
		return false
	}
	return h.isConcreteModelFree(realm, bare, clean)
}

// isUserModelAllowed 判断客户端请求的模型标识是否允许当前用户访问。
func (h *Handler) isUserModelAllowed(u *usermgr.User, reqModel string) bool {
	if u == nil || !u.IsModelRestricted() {
		return true
	}
	clean := strings.TrimSpace(reqModel)
	if clean == "" {
		return false
	}

	// 1. 管理员显式放行的模型名 / 别名 / 通配符
	if matchesAllowedModelList(u.AllowedModels, clean) {
		if IsFreeRouteAlias(clean) {
			return len(h.filterAllowedCandidates(u, clean, h.GetFreeModelCandidates())) > 0
		}
		return true
	}

	// 2. 自动免费模型池路由别名（仅 free_only 模式默认放行；custom 模式需显式入选）
	if IsFreeRouteAlias(clean) {
		if !u.IsFreeImplicitlyAllowed() {
			return false
		}
		return len(h.filterAllowedCandidates(u, clean, h.GetFreeModelCandidates())) > 0
	}

	// 3. 混元免费模型别名（仅 free_only 模式默认放行）
	if u.IsFreeImplicitlyAllowed() && (len(h.ResolveHunyuanFreeCandidates(clean)) > 0 || (!h.isPaidModelOverride(clean) && isBuiltinZeroCreditModel(clean))) {
		return true
	}

	// 4. dsh 智能体、视频与生图模型除非管理员显式放行，否则一律禁止
	realm, bare := h.resolveModelWithAliases(clean)
	if isDshVirtualModel(clean, bare) || isVideoModel(clean) || isVideoModel(bare) || isImageModel(clean) || isImageModel(bare) {
		return false
	}

	// 5. 若为静态单模型别名或常规模型名，检查其解析目标是否在白名单或（free_only 模式下）是否为免费模型
	full := bare
	if realm != "" {
		full = realm + ":" + bare
	}
	if full != "" && matchesAllowedModelList(u.AllowedModels, full) {
		return true
	}
	if u.IsFreeImplicitlyAllowed() && h.isConcreteModelFree(realm, bare, clean) {
		return true
	}

	// 6. 自定义路由组 / 逗号别名：仅当至少存在一个允许的具体候选时放行（实际执行仍会过滤）
	if h != nil && h.cfg.ModelRoutes != nil {
		if _, ok := h.cfg.ModelRoutes[clean]; ok {
			return len(h.filterAllowedCandidates(u, clean, h.ResolveModelCandidates(clean))) > 0
		}
		if _, ok := h.cfg.ModelRoutes[strings.ToLower(clean)]; ok {
			return len(h.filterAllowedCandidates(u, clean, h.ResolveModelCandidates(clean))) > 0
		}
	}
	if h != nil && h.cfg.ModelAliases != nil {
		if t, ok := h.cfg.ModelAliases[clean]; ok && strings.Contains(t, ",") {
			return len(h.filterAllowedCandidates(u, clean, h.ResolveModelCandidates(clean))) > 0
		}
		if t, ok := h.cfg.ModelAliases[strings.ToLower(clean)]; ok && strings.Contains(t, ",") {
			return len(h.filterAllowedCandidates(u, clean, h.ResolveModelCandidates(clean))) > 0
		}
	}

	return false
}

// filterAllowedCandidates 对解析后的候选模型列表按用户权限进行过滤，严防路由池或别名回退到未授权付费模型。
func (h *Handler) filterAllowedCandidates(u *usermgr.User, origReqModel string, candidates []string) []string {
	if u == nil || !u.IsModelRestricted() {
		return candidates
	}
	explicitlyAllowedOrigin := matchesAllowedModelList(u.AllowedModels, origReqModel)
	out := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		clean := strings.TrimSpace(c)
		if clean == "" || seen[clean] {
			continue
		}
		allowed := h.isConcreteCandidateAllowedForUser(u, clean)
		if !allowed && explicitlyAllowedOrigin {
			loOrig := strings.ToLower(strings.TrimSpace(origReqModel))
			if !IsFreeRouteAlias(origReqModel) && loOrig != "" && loOrig != "auto" && loOrig != "default-model" {
				allowed = true
			} else {
				r, b := resolveModel(clean)
				if h.isConcreteModelFree(r, b, clean) {
					allowed = true
				}
			}
		}
		if allowed {
			seen[clean] = true
			out = append(out, clean)
		}
	}
	return out
}

// normalizeModelForUser 规范化对话请求的默认模型：受限用户未传 model 或传 auto/default-model 时按权限路由。
func (h *Handler) normalizeModelForUser(u *usermgr.User, reqModel string) string {
	clean := strings.TrimSpace(reqModel)
	lower := strings.ToLower(clean)
	if u != nil && u.IsModelRestricted() {
		if lower == "" || lower == "auto" || lower == "default-model" {
			if h.isUserModelAllowed(u, clean) {
				return clean
			}
			if h.isUserModelAllowed(u, "auto-free") {
				return "auto-free"
			}
			if u.EffectiveModelScope() == usermgr.ModelScopeCustom && lower == "" {
				for _, m := range u.AllowedModels {
					trimmed := strings.TrimSpace(m)
					if trimmed != "" && !strings.Contains(trimmed, "*") {
						return trimmed
					}
				}
			}
		}
	}
	return clean
}

// isModelUnusableForPool 判断某模型在当前账号池中是否完全不可用（对应域无活跃号，或全部活跃号均 11102 不支持）。
// 同时支持带前缀（cn:/global:）和裸模型 ID（无前缀时要求至少一个域存在未屏蔽的活跃账号）。
func (h *Handler) isModelUnusableForPool(modelID string) bool {
	if h == nil || h.cfg.Pool == nil {
		return false
	}
	clean := strings.TrimSpace(modelID)
	if clean == "" || IsFreeRouteAlias(clean) || isDshVirtualModel(clean, stripModelRealmPrefix(clean)) {
		return false
	}
	realm := ""
	bare := clean
	if strings.HasPrefix(strings.ToLower(clean), "global:") {
		realm = "global"
		bare = clean[len("global:"):]
	} else if strings.HasPrefix(strings.ToLower(clean), "cn:") {
		realm = "cn"
		bare = clean[len("cn:"):]
	}
	statuses := h.cfg.Pool.List()
	if len(statuses) == 0 {
		return false
	}
	activeInRealm := 0
	blockedInRealm := 0
	for _, st := range statuses {
		if st.Disabled || st.ManualDisabled {
			continue
		}
		if realm != "" && st.Realm != realm {
			continue
		}
		activeInRealm++
		for _, rm := range st.RateLimitedModels {
			if strings.EqualFold(rm.Model, bare) {
				low := strings.ToLower(rm.Reason)
				if strings.Contains(low, "11102") || strings.Contains(low, "not available") || strings.Contains(low, "not supported") {
					blockedInRealm++
				}
				break
			}
		}
	}
	return activeInRealm == 0 || blockedInRealm >= activeInRealm
}

// isModelEntryAllowedForUser 判断 /v1/models 目录条目是否应对当前用户可见。
func (h *Handler) isModelEntryAllowedForUser(u *usermgr.User, entry map[string]any) bool {
	if u == nil || !u.IsModelRestricted() {
		return true
	}
	id, _ := entry["id"].(string)
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	// 受限 / free 用户自动屏蔽池内不可用模型（无对应域号或全部 11102 不支持）
	if h.isModelUnusableForPool(id) {
		return false
	}

	// dsh 与视频条目除非在 AllowedModels 中显式授权，否则隐藏
	if cat, _ := entry["category"].(string); strings.EqualFold(cat, "video") {
		return matchesAllowedModelList(u.AllowedModels, id)
	}
	if mod, _ := entry["modality"].(string); strings.EqualFold(mod, "video") {
		return matchesAllowedModelList(u.AllowedModels, id)
	}
	if isDshVirtualModel(id, stripModelRealmPrefix(id)) || isVideoModel(id) || isImageModel(id) {
		return matchesAllowedModelList(u.AllowedModels, id)
	}
	if ownedBy, _ := entry["owned_by"].(string); ownedBy == "alias" || ownedBy == "custom" {
		return matchesAllowedModelList(u.AllowedModels, id)
	}

	if u.IsFreeImplicitlyAllowed() {
		if credits, _ := entry["credits"].(string); credits != "" && IsFreeCredits(credits) {
			return true
		}
	}
	return h.isUserModelAllowed(u, id)
}

func modelAccessDeniedMessage(modelID string) string {
	clean := strings.TrimSpace(modelID)
	if clean == "" {
		clean = "(empty)"
	}
	return fmt.Sprintf("model %q is not allowed for this API key (only free models and admin-approved models are permitted)", clean)
}
