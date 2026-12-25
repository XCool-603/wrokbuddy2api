// Package server 暴露 OpenAI 兼容 HTTP 接口，内部驱动 pool 挑号 + upstream 转发。
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/dshmgr"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/session"
	"workbuddy2api/internal/upstream"
	"workbuddy2api/internal/usermgr"
)

// contextKey 用于在 HTTP Context 中传递用户信息
type contextKey string

const userContextKey contextKey = "wb2a_user"

// Config handler 依赖。
type Config struct {
	Pool      *pool.Pool
	Upstream  *upstream.Client
	APIKey    string // 空 = 不鉴权（兼容单机模式）
	MaxRotate int    // 单请求最多换号次数，默认 3
	// Session 会话粘性路由器（可选；nil = 关闭粘性，纯 Pick 轮换）。
	Session *session.Router
	// StickyCount 返回当前粘性会话绑定数（供 /status）；nil 时报告 0。
	StickyCount func() int
	// RedisMode 观测字段（"upstash" / "noop"），供 /status 透出。
	RedisMode    string
	SoftCooldown time.Duration // 429/限流文案软冷却基数，默认 600s（连续触发指数退避，封顶 soft_rate_max）
	RefreshSkew  time.Duration // token 提前刷新窗口，默认 10m

	// PromptMode "passthrough"（默认，透传客户端原始 system）/ "custom"（网关替换）。
	PromptMode string
	// PromptText custom 模式下注入的系统提示词文本（来自 config.PromptText）。
	PromptText string

	// GlobalEnabled global realm 路由开关（config global.enabled，缺省 true）。
	// handler 侧第三道闸（与 main 注入 auth 开关、upstream.GlobalEnabled 呼应）：
	// false（显式逃生门）时即便 auth realm=global 也不提供 global: 模型名
	// （modelList 不列 global 名单）。
	GlobalEnabled bool

	// AdminEnabled 运维管理端点开关（config admin.enabled，默认 false）。
	// 关闭时 /admin/* 一律 404（而非 403——不向外暴露"这里存在管理面"）。
	AdminEnabled bool

	// ConfigPath 配置文件路径（用于面板动态修改保存配置，缺省 config.json）
	ConfigPath string

	// StateFile 状态文件路径（用于推导 persistent settings.json，位于 ./data/）
	StateFile string

	// WebPassword 控制台访问密码（非空时启用 WebUI 登录鉴权，空则单机免密）
	WebPassword string

	// UserMgr 用户与角色权限管理器
	UserMgr *usermgr.Manager

	// AuthDir 账号授权文件存放目录（对应 config.json 的 auth_dir，默认 ./auths）
	AuthDir string

	// DshMgr DeepSeek Harness 进程管理器
	DshMgr *dshmgr.Manager

	// StopFunc 终止服务上下文（用于升级完成后触发优雅重启或退出）
	StopFunc func()

	// QueueTimeout 账号在途满载排队等待超时时间，默认 60s
	QueueTimeout time.Duration

	// ModelAliases 虚拟模型别名映射表
	ModelAliases map[string]string

	// ModelRoutes 虚拟模型路由组映射表（如 "auto-free": ["deepseek-v4.1-flash", "glm-4-flash"]）
	ModelRoutes map[string][]string

	// FreeModels 自定义免费模型优先级列表
	FreeModels []string

	// AutoFreeEnabled 是否在 /v1/models 中透出智能免费模型路由池（默认关闭纯测试隔离，生产通过配置默认开启）
	AutoFreeEnabled bool

	// AlertMgr 运维风控告警通知管理器（可选）
	AlertMgr *AlertManager

	// RunTasksFunc 执行全量成长任务与最新活动任务自动化（可选）
	RunTasksFunc func()

	// RunTasksAccountsFunc 对指定账号同步执行全量成长任务与最新活动并返回日志（可选）
	RunTasksAccountsFunc func(ctx context.Context, targets []string, authDir string) (string, error)

	// RunTravelFunc 执行猫猫旅行巡检自动化（领养 / 派出 / 领奖）（可选）
	RunTravelFunc func()

	// ListenAddr 服务监听地址（用于控制台展示当前运行端口与网卡 IP）
	ListenAddr string
	// IPWhitelistEnabled 是否启用 AI 接口 IP 白名单防扫描
	IPWhitelistEnabled bool
	// AllowedIPs 允许访问 AI 接口的 IP / CIDR 列表
	AllowedIPs []string
	// AllowLocalhost 开启白名单时是否始终放行本机回环（默认 nil = true）
	AllowLocalhost *bool

	// CheckinEnabled 是否启用每日定时自动签到（nil = true）
	CheckinEnabled *bool
	// CheckinHours 每日定时自动签到小时列表（CST，空则默认 [9, 21]）
	CheckinHours []int
	// ExpiringSoon 快过期积分判定窗口（<=0 时回落默认 7 天）
	ExpiringSoon time.Duration
}

func (h *Handler) expiringSoonWindow() time.Duration {
	if h != nil && h.cfg.ExpiringSoon > 0 {
		return h.cfg.ExpiringSoon
	}
	return 7 * 24 * time.Hour
}

// notFoundCooldown 上游 404 的固定短冷却时长。
const notFoundCooldown = 60 * time.Second

// wafCooldownBase WAF 403 软冷却基数。
const wafCooldownBase = 60 * time.Second

// ServiceName 网关身份标识。经 /healthz 响应体 service 字段与 X-Service 头同时透出。
const ServiceName = "workbuddy2api"

// CurrentVersion 当前发布版本
const CurrentVersion = "v1.3.10"

// dumpReqMinBytes WB2A_DUMP_REQ 调试落盘的"大请求"固定阈值（4MB）。
const dumpReqMinBytes = 4 << 20

// Handler 主路由。
type Handler struct {
	cfg     Config
	keyMu   sync.RWMutex
	webMu   sync.RWMutex
	ipMu    sync.RWMutex
	mux     *http.ServeMux
	degrade degradeGate
	// wafIP WAF IP 级拦截状态机（fail-fast，wafip.go）：短窗多号 WAF 403 →
	// 激活期轮转遇 WAF 403 直接终止（不放大请求量）。进程内状态、重启清零。
	wafIP           wafIPGate
	inFlightTracker *InFlightTracker
	alertMgr        *AlertManager
	modelBreaker    *ModelCircuitBreaker
	ipWL               IPWhitelistConfig
	ipPrefixes         []netip.Prefix
	runtimeIPs         []string
	paidMu             sync.RWMutex
	observedPaidModels map[string]bool
}

func (h *Handler) getAuthDir() string {
	if h.cfg.AuthDir != "" {
		return h.cfg.AuthDir
	}
	return "./auths"
}

func (h *Handler) GetAPIKey() string {
	h.keyMu.RLock()
	defer h.keyMu.RUnlock()
	return h.cfg.APIKey
}

func (h *Handler) SetAPIKey(k string) {
	h.keyMu.Lock()
	defer h.keyMu.Unlock()
	h.cfg.APIKey = k
}

func (h *Handler) GetWebPassword() string {
	h.webMu.RLock()
	defer h.webMu.RUnlock()
	return h.cfg.WebPassword
}

func (h *Handler) SetWebPassword(p string) {
	h.webMu.Lock()
	defer h.webMu.Unlock()
	h.cfg.WebPassword = p
}

// NewHandler 构建 handler。
func NewHandler(cfg Config) *Handler {
	if cfg.MaxRotate <= 0 {
		cfg.MaxRotate = 3
	}
	if cfg.SoftCooldown <= 0 {
		cfg.SoftCooldown = 600 * time.Second // 软限流基数（连续触发按指数退避放大）
	}
	if cfg.RefreshSkew <= 0 {
		cfg.RefreshSkew = 10 * time.Minute
	}
	if cfg.PromptMode == "" {
		cfg.PromptMode = "passthrough" // 缺省 passthrough：透传客户端原始 system
	}
	if cfg.QueueTimeout <= 0 {
		cfg.QueueTimeout = 60 * time.Second
	}
	if cfg.AlertMgr == nil {
		cfg.AlertMgr = NewAlertManager(AlertConfig{Enabled: false})
	}
	if cfg.Pool == nil {
		cfg.Pool = pool.New("")
	}
	h := &Handler{
		cfg:                cfg,
		mux:                http.NewServeMux(),
		inFlightTracker:    NewInFlightTracker(),
		alertMgr:           cfg.AlertMgr,
		modelBreaker:       NewModelCircuitBreaker(),
		observedPaidModels: make(map[string]bool),
	}
	h.loadObservedPaidModels()
	h.initIPWhitelist(cfg)
	h.mux.HandleFunc("POST /v1/chat/completions", h.withAuth(h.chatCompletions))
	h.mux.HandleFunc("POST /v1/responses", h.withAuth(h.responsesHandler))
	h.mux.HandleFunc("POST /v1/messages", h.withAuth(h.messagesHandler))
	h.mux.HandleFunc("POST /v1/messages/count_tokens", h.withAuth(h.messagesCountTokensHandler))
	h.mux.HandleFunc("POST /v1/images/generations", h.withAuth(h.imageGenerations))
	h.mux.HandleFunc("POST /v2/images/generations", h.withAuth(h.imageGenerations))
	h.mux.HandleFunc("POST /v1/images/edits", h.withAuth(h.imageEdits))
	h.mux.HandleFunc("POST /v2/images/edits", h.withAuth(h.imageEdits))
	h.mux.HandleFunc("POST /v1/videos/generations", h.withAuth(h.videoGenerations))
	h.mux.HandleFunc("POST /v2/videos/generations", h.withAuth(h.videoGenerations))
	h.mux.HandleFunc("POST /v1/videos/tasks", h.withAuth(h.videoTasksPost))
	h.mux.HandleFunc("POST /v2/videos/tasks", h.withAuth(h.videoTasksPost))
	h.mux.HandleFunc("GET /v1/videos/tasks/{id}", h.withAuth(h.videoTaskGet))
	h.mux.HandleFunc("GET /v1/videos/tasks", h.withAuth(h.videoTaskGet))
	h.mux.HandleFunc("GET /v1/models", h.withAuth(h.models))
	h.mux.HandleFunc("GET /status", h.withAdminAuth(h.status))
	h.mux.HandleFunc("GET /v1/stats", h.withAdminAuth(h.stats))
	h.mux.HandleFunc("POST /v1/stats/reset", h.withAdminAuth(h.statsReset))
	// 运维管理端点（默认关闭，config admin.enabled 开启后生效）。
	if cfg.AdminEnabled {
		h.mux.HandleFunc("POST /admin/accounts/{uid}/disable", h.withAdminAuth(h.adminAccountDisable))
		h.mux.HandleFunc("POST /admin/accounts/{uid}/enable", h.withAdminAuth(h.adminAccountEnable))
		h.mux.HandleFunc("POST /admin/accounts/{uid}/revive", h.withAdminAuth(h.adminAccountRevive))
	}
	h.mux.HandleFunc("GET /healthz", h.healthz)
	h.RegisterWebUI()
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 安全防护响应头 (Security Headers)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("X-XSS-Protection", "1; mode=block")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")

	h.mux.ServeHTTP(w, r)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allowed, clientIP := h.IsIPAllowed(r)
		if !allowed {
			log.Printf("WARN: [security] IP 未在白名单中被拦截: ip=%s method=%s path=%s", clientIP, r.Method, r.URL.Path)
			writeOpenAIError(w, http.StatusForbidden, "ip_not_allowed", "access denied: client IP is not in whitelist")
			return
		}
		if globalAuthLimiter.isAPIKeyLocked(clientIP) {
			log.Printf("WARN: [security] 疑似恶意扫描/爆破 Key 暂时拦截: ip=%s path=%s", clientIP, r.URL.Path)
			writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "too many invalid API key attempts, try again later")
			return
		}
		currentKey := h.GetAPIKey()
		authz := r.Header.Get("Authorization")
		provided := strings.TrimPrefix(authz, "Bearer ")
		if provided == "" && r.Header.Get("x-api-key") != "" {
			provided = r.Header.Get("x-api-key")
		}

		// 1. 如果配置了 UserMgr，优先尝试校验用户专属 API Key
		if h.cfg.UserMgr != nil && provided != "" {
			if u, ok := h.cfg.UserMgr.FindByAPIKey(provided); ok {
				globalAuthLimiter.resetAPIKeyFail(clientIP)
				// 命中用户专属 API Key：校验 RPM 限频与每日积分配额 (F-07)
				if err := h.cfg.UserMgr.CheckRPM(provided); err != nil {
					writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", err.Error())
					return
				}
				if err := h.cfg.UserMgr.CheckDailyCredit(provided); err != nil {
					writeOpenAIError(w, http.StatusForbidden, "quota_exceeded", err.Error())
					return
				}
				// 注入 Request Context 并放行
				ctx := context.WithValue(r.Context(), userContextKey, u)
				next(w, r.WithContext(ctx))
				return
			}
		}

		// 2. 校验全局主 API Key（系统/管理员 Key）
		if currentKey != "" {
			if provided == "" ||
				subtle.ConstantTimeCompare([]byte(provided), []byte(currentKey)) != 1 {
				globalAuthLimiter.recordAPIKeyFail(clientIP)
				writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
				return
			}
		}

		globalAuthLimiter.resetAPIKeyFail(clientIP)
		// 未设置 currentKey 或命中全局 Key，视为系统管理员身份
		if h.cfg.UserMgr != nil {
			if adminUser, ok := h.cfg.UserMgr.FindByUsername("admin"); ok {
				ctx := context.WithValue(r.Context(), userContextKey, adminUser)
				next(w, r.WithContext(ctx))
				return
			}
		}

		next(w, r)
	}
}

// withAdminAuth 要求管理/运维型 API 端点仅限管理员（或未启用多租户时的全局主 API Key）访问，
// 防止受限/普通租户通过共享 API Key 读取账号池资产或操纵系统状态。
func (h *Handler) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return h.withAuth(func(w http.ResponseWriter, r *http.Request) {
		if h.cfg.UserMgr != nil {
			u := requestUser(r)
			if u == nil || u.Role != usermgr.RoleAdmin {
				writeOpenAIError(w, http.StatusForbidden, "admin_required", "admin privileges required for this endpoint")
				return
			}
		}
		next(w, r)
	})
}

// ---------------------------------------------------------------------------
// 通用 JSON 与 OpenAI 错误响应助手
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "api_error",
			"code":    code,
		},
	})
}

// writeOpenAIErrorHint 同 writeOpenAIError，另在 error 对象上附加 error.gateway_hint
func writeOpenAIErrorHint(w http.ResponseWriter, status int, code, msg, hint string) {
	if hint == "" {
		writeOpenAIError(w, status, code, msg)
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message":      msg,
			"type":         "api_error",
			"code":         code,
			"gateway_hint": hint,
		},
	})
}
