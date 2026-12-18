package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

// realmFake 捕获出站 chat 请求的 authz/model/path/messages 数的双域 fake upstream。
// GlobalEnabled=true（生产接线语义），base 假值无实际连接。
type realmFake struct {
	up *upstream.Client

	mu    sync.Mutex
	authz string
	model string
	path  string
	msgs  int
}

func newRealmFake(t *testing.T) *realmFake {
	t.Helper()
	cf := &realmFake{}
	cf.up = &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Path, "/billing/") {
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"data":{}}`)),
				}, nil
			}
			cf.mu.Lock()
			defer cf.mu.Unlock()
			cf.authz = r.Header.Get("Authorization")
			cf.path = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			cf.model, _ = req["model"].(string)
			if ms, ok := req["messages"].([]any); ok {
				cf.msgs = len(ms)
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sseOK)),
			}, nil
		})},
		ChatBaseCN:        "https://fake.cn",
		BillingBaseCN:     "https://fake.cn",
		ChatBaseGlobal:    "https://fake.global",
		BillingBaseGlobal: "https://fake.global",
		GlobalEnabled:     true,
	}
	return cf
}

// TestChatRealmSelectionAndBodyRewrite 断言 realm 贯穿：
// global: 前缀 → 全局号 + 出站 body 剥前缀 + /v2 路径（#119 固定单路径） + ensureConsoleSystem 补 system；
// 裸名 → CN 号 + /v2 路径 + body 原样（零回归）。
// TestModelsGlobalListGating 断言 GlobalEnabled 逃生门仍生效：true 时 global 域探测名单
// 可列出（带 global: 前缀）、false 时 global 名单不出现（纯动态，两侧均无静态兜底——
// 无可上游时列表为空，不再断言具体模型名）。
func TestModelsGlobalListGating(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
	resetModelsCache()
	// 无健康上游（fake base 不可达）→ CN/global 两域均拉取失败 → 空列表（纯动态）。
	p := testPoolWith(&auth.Auth{UID: "g1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999})
	up := &upstream.Client{
		HTTP:           &http.Client{},
		ChatBaseCN:     "https://fake.cn",
		ChatBaseGlobal: "https://fake.global",
		GlobalEnabled:  true,
	}
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true})
	for _, m := range h.modelList() {
		if strings.HasPrefix(m["id"].(string), "global:") {
			t.Fatalf("pure-dynamic: unreachable upstream must not list global models: %q", m["id"])
		}
	}

	// 缺省（GlobalEnabled=false）不列 global 名单（逃生门）。
	h2 := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: false})
	for _, m := range h2.modelList() {
		if strings.HasPrefix(m["id"].(string), "global:") {
			t.Fatalf("GlobalEnabled=false: global: model %q should not be listed", m["id"])
		}
	}
}

func TestChatRealmSelectionAndBodyRewrite(t *testing.T) {
	auth.SetGlobalEnabled(true)
	t.Cleanup(func() { auth.SetGlobalEnabled(true) })
	cf := newRealmFake(t)
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "g1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: true})

	// global: 前缀请求
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:gpt-5.4","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("global chat code=%d body=%s", rec.Code, rec.Body)
	}
	cf.mu.Lock()
	gotAuthz, gotModel, gotPath, gotMsgs := cf.authz, cf.model, cf.path, cf.msgs
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_gl" {
		t.Errorf("global chat authz=%q want g1 Bearer", gotAuthz)
	}
	if gotModel != "gpt-5.4" {
		t.Errorf("global chat outbound model=%q want gpt-5.4 (prefix stripped)", gotModel)
	}
	if gotPath != "/v2/chat/completions" {
		t.Errorf("global chat path=%q want /v2/chat/completions", gotPath)
	}
	if gotMsgs != 2 { // ensureConsoleSystem：user 前置补 system
		t.Errorf("global chat messages=%d want 2 (system fallback)", gotMsgs)
	}

	// 裸名请求（CN 零回归）
	cf.mu.Lock()
	cf.authz, cf.model, cf.path, cf.msgs = "", "", "", 0
	cf.mu.Unlock()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != 200 {
		t.Fatalf("cn chat code=%d body=%s", rec.Code, rec.Body)
	}
	cf.mu.Lock()
	gotAuthz, gotModel, gotPath, gotMsgs = cf.authz, cf.model, cf.path, cf.msgs
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_cn" {
		t.Errorf("cn chat authz=%q want cn1 Bearer", gotAuthz)
	}
	if gotModel != "glm-5.2" {
		t.Errorf("cn chat outbound model=%q want glm-5.2", gotModel)
	}
	if gotPath != "/v2/chat/completions" {
		t.Errorf("cn chat path=%q want /v2/chat/completions", gotPath)
	}
	if gotMsgs != 1 { // CN 不补 system
		t.Errorf("cn chat messages=%d want 1 (no system fallback)", gotMsgs)
	}
}

// TestChatRealmGlobalAbortedNoGlobalAccount 逃生门双保险：默认开启后，仅池里没有 global
// 账号时，global: 前缀请求无可选号 → 503（不跨 realm 用 CN 号顶上）。
func TestChatRealmGlobalAbortedNoGlobalAccount(t *testing.T) {
	cf := newRealmFake(t)
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: true})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:gpt-5.4","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no global account: code=%d want 503 (must not fall back to cn)", rec.Code)
	}
}

// TestChatRealmGlobalDisabledEscapeHatch 逃生门：config GlobalEnabled=false 时，即便默认
// 开启（auth.Realm() 判 global 账号），也没有 global 上游可路由，请求回落 CN 路径（200，
// 不崩溃、不泄漏 global 凭据）。
func TestChatRealmGlobalDisabledEscapeHatch(t *testing.T) {
	cf := newRealmFake(t)
	cf.up.GlobalEnabled = false
	p := testPoolWith(
		&auth.Auth{UID: "g1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: false})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:gpt-5.4","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("global disabled escape hatch: code=%d want 200 (routes CN path)", rec.Code)
	}
	cf.mu.Lock()
	gotPath := cf.path
	cf.mu.Unlock()
	if gotPath != "/v2/chat/completions" {
		t.Errorf("global disabled escape hatch: path=%q want CN /v2/chat/completions", gotPath)
	}
}

// TestChatDualRealmFailoverGlobalToCN 验证：当 global 账号对某同价付费模型处于限流冷却时，
// 请求 global:glm-5.3 自动故障转移到可用的 CN 账号成功响应（注：global 免费模型如 deepseek-v4.1-flash 严禁跨区烧 CN 付费积分）。
func TestChatDualRealmFailoverGlobalToCN(t *testing.T) {
	cf := newRealmFake(t)
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "gl1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	p.CooldownSoftForModel("gl1", time.Minute, time.Now().Add(10*time.Minute), "glm-5.3", "6004")
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: true})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:glm-5.3","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("failover should succeed: code=%d", rec.Code)
	}
	cf.mu.Lock()
	gotAuthz := cf.authz
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_cn" {
		t.Errorf("failover should route to cn account at_cn, got %s", gotAuthz)
	}
}

// TestChatDualRealmFailoverCNToGlobal 验证：当 CN 账号对某模型处于限流冷却时，
// 请求 cn:deepseek-v4.1-flash 自动故障转移到可用的 Global 账号成功响应。
func TestChatDualRealmFailoverCNToGlobal(t *testing.T) {
	cf := newRealmFake(t)
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "gl1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	p.CooldownSoftForModel("cn1", time.Minute, time.Now().Add(10*time.Minute), "deepseek-v4.1-flash", "6004")
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: true})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"cn:deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("failover should succeed: code=%d", rec.Code)
	}
	cf.mu.Lock()
	gotAuthz := cf.authz
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_gl" {
		t.Errorf("failover should route to global account at_gl, got %s", gotAuthz)
	}
}

// TestChatDualRealmFailoverWhenGlobalAccountDeadForHy4Free 验证：当 global 账号整体冷却/挂掉时，
// 客户端无论使用 hy4free 还是 global:hy4-preview，均能自动由国内健康的 hy4-preview 账号无缝补位！
func TestChatDualRealmFailoverWhenGlobalAccountDeadForHy4Free(t *testing.T) {
	cf := newRealmFake(t)
	p := testPoolWith(
		&auth.Auth{UID: "cn1", AccessToken: "at_cn", Domain: "www.codebuddy.cn", ExpiresAt: 9999999999},
		&auth.Auth{UID: "gl1", AccessToken: "at_gl", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	// 模拟 global 账号全挂（整机冷却）
	p.Cooldown("gl1", pool.CoolSoft, 2*time.Hour, "test-dead")
	h := NewHandler(Config{Pool: p, Upstream: cf.up, GlobalEnabled: true})

	// 1. 测试 hy4free 别名自动跨域补位
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"hy4free","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("hy4free failover should succeed: code=%d body=%s", rec.Code, rec.Body)
	}
	cf.mu.Lock()
	gotAuthz := cf.authz
	gotModel := cf.model
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_cn" {
		t.Errorf("hy4free failover should route to cn1 at_cn, got %s", gotAuthz)
	}
	if gotModel != "hy4free" {
		t.Errorf("hy4free outbound model should be hy4free (0 credit), got %s", gotModel)
	}

	// 1.5 测试 global:hy4free 在 global 账号健康时直出 hy4free，不误映射成收费的 hy4-preview
	p.ClearCooling("gl1")
	cf.mu.Lock()
	cf.authz = ""
	cf.model = ""
	cf.mu.Unlock()
	recFree := httptest.NewRecorder()
	h.ServeHTTP(recFree, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:hy4free","messages":[{"role":"user","content":"hi"}]}`)))
	if recFree.Code != http.StatusOK {
		t.Fatalf("global:hy4free should succeed: code=%d body=%s", recFree.Code, recFree.Body)
	}
	cf.mu.Lock()
	gotAuthz = cf.authz
	gotModel = cf.model
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_gl" {
		t.Errorf("global:hy4free should route to gl1 at_gl, got %s", gotAuthz)
	}
	if gotModel != "hy4free" {
		t.Errorf("global:hy4free outbound model should be hy4free (not paid hy4-preview), got %s", gotModel)
	}

	// 2. 测试 global:hy4-preview 在 global 账号全挂时自动由国内补位
	p.Cooldown("gl1", pool.CoolSoft, 2*time.Hour, "test-dead")
	cf.mu.Lock()
	cf.authz = ""
	cf.model = ""
	cf.mu.Unlock()
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:hy4-preview","messages":[{"role":"user","content":"hi"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("global:hy4-preview failover should succeed: code=%d body=%s", rec2.Code, rec2.Body)
	}
	cf.mu.Lock()
	gotAuthz = cf.authz
	gotModel = cf.model
	cf.mu.Unlock()
	if gotAuthz != "Bearer at_cn" {
		t.Errorf("global:hy4-preview failover should route to cn1 at_cn, got %s", gotAuthz)
	}
	if gotModel != "hy4-preview" {
		t.Errorf("global:hy4-preview outbound model should be hy4-preview, got %s", gotModel)
	}
}

// TestFreeModelCreditChargeMarksRateLimitedAndSwitchesAccount 验证：
// 免费模型（如 global:hy4free）在某账号返回 credit > 0 或 quota.percent >= 100 时，
// 立即把该账号在该免费模型标记为限流冷却并自动切到下一个账号；全部免费账号都限流后返回 429，
// 不继续扣费，同时同一账号调用其他模型（如 gpt-5.4）完全不受影响。
func TestFreeModelCreditChargeMarksRateLimitedAndSwitchesAccount(t *testing.T) {
	resetUnix := time.Now().Add(12 * time.Hour).Unix()
	var mu sync.Mutex
	var usedAuthz []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		authz := r.Header.Get("Authorization")
		mu.Lock()
		usedAuthz = append(usedAuthz, authz)
		mu.Unlock()
		_, _ = io.WriteString(w, fmt.Sprintf(
			"data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"+
				"data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":10,\"credit\":0.25,\"quota\":{\"model\":\"hy4\",\"percent\":100,\"reset_at\":\"%d\"}}}\n\n"+
				"data: [DONE]\n\n", resetUnix))
	}))
	defer srv.Close()

	p := testPoolWith(
		&auth.Auth{UID: "gl1", AccessToken: "at_gl1", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
		&auth.Auth{UID: "gl2", AccessToken: "at_gl2", Domain: "www.workbuddy.ai", ExpiresAt: 9999999999},
	)
	up := &upstream.Client{
		HTTP: srv.Client(), ChatHTTP: srv.Client(),
		GlobalEnabled: true, ChatBaseGlobal: srv.URL, BillingBaseGlobal: srv.URL,
	}
	h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true, MaxRotate: 3})

	// 第 1 次：选中其中 1 个账号，因返回 credit=0.25 -> 立即对该账号的 hy4free 限流
	reqBody := `{"model":"global:hy4free","stream":true,"conversation_id":"sticky-free-conv","messages":[{"role":"user","content":"hi"}]}`
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("req1 code=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// 第 2 次（哪怕同会话粘性）：必须自动切换到另一个账号！
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("req2 code=%d body=%s", rec2.Code, rec2.Body.String())
	}

	mu.Lock()
	first, second := usedAuthz[0], usedAuthz[1]
	mu.Unlock()
	if first == second {
		t.Fatalf("expected account switch after free quota credit charge, got same authz twice: %s", first)
	}

	// 第 3 次：两个账号的 hy4free 都已被限流，必须返回 429 阻止继续扣费！
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(reqBody)))
	if rec3.Code != http.StatusTooManyRequests {
		t.Fatalf("req3 expected 429 rate-limited when all free accounts exhausted, got %d body=%s", rec3.Code, rec3.Body.String())
	}

	// 但同一个账号调用其他收费模型（如 global:gpt-5.4）不受免费模型限流影响，仍正常放行
	recOther := httptest.NewRecorder()
	h.ServeHTTP(recOther, httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"global:gpt-5.4","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if recOther.Code != http.StatusOK {
		t.Fatalf("other model global:gpt-5.4 should remain healthy, got %d body=%s", recOther.Code, recOther.Body.String())
	}
}
