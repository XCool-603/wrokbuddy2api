package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
	"workbuddy2api/internal/usermgr"
)

func TestRestrictedUserModelPermissionsAndSharePool(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := usermgr.New(filepath.Join(tmpDir, "users.json"), "admin123456", "sk-admin-key")
	if err != nil {
		t.Fatalf("usermgr.New: %v", err)
	}

	// 创建一个管理员持有的非 public 账号，用于验证 AllowSharedPool
	p := pool.New("")
	acctCN := &auth.Auth{
		UID:         "owner_acct_1",
		Nickname:    "OwnerAcct",
		Domain:      "www.codebuddy.cn",
		Owner:       "u_some_private_owner",
		AccessToken: "tok_owner_acct",
		ExpiresAt:   9999999999,
	}
	acctCN.SetRealm("cn")
	acctGL := &auth.Auth{
		UID:         "owner_acct_global",
		Nickname:    "OwnerGlobal",
		Domain:      "www.workbuddy.ai",
		Owner:       "u_some_private_owner",
		AccessToken: "tok_owner_global",
		ExpiresAt:   9999999999,
	}
	acctGL.SetRealm("global")
	p.Add(acctCN)
	p.Add(acctGL)

	// 捕获发往假上游的模型名，确保永远不会落入未授权的付费模型（如 deepseek-v4.1-flash）
	var upstreamModels []string
	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/models") || strings.Contains(r.URL.Path, "models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"data":[
				{"id":"hy4free","name":"Hunyuan 4 Free","credits":"x0.00"},
				{"id":"hy3","name":"Hunyuan 3","credits":"x0.00"},
				{"id":"deepseek-v4.1-flash","name":"DeepSeek Flash","credits":"x0.11"},
				{"id":"glm-5","name":"GLM-5","credits":"x0.25"},
				{"id":"claude-4.5-sonnet","name":"Claude 4.5 Sonnet","credits":"x1.00"},
				{"id":"gpt-5.2","name":"GPT 5.2","credits":"x1.00"}
			]}`))
			return
		case strings.Contains(r.URL.Path, "chat"):
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if m, ok := reqBody["model"].(string); ok {
				upstreamModels = append(upstreamModels, m)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
			return
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer fakeUpstream.Close()

	upClient := upstream.New()
	upClient.ChatBaseCN = fakeUpstream.URL
	upClient.ChatBaseGlobal = fakeUpstream.URL
	upClient.BillingBaseCN = fakeUpstream.URL
	upClient.BillingBaseGlobal = fakeUpstream.URL
	upClient.HTTP = fakeUpstream.Client()

	dynamicModelsCache.Lock()
	prevIDs, prevFetched, prevLastFail := dynamicModelsCache.ids, dynamicModelsCache.fetched, dynamicModelsCache.lastFail
	dynamicModelsCache.ids = []upstream.ModelInfo{
		{ID: "hy4free", Name: "Hunyuan 4 Free", Credits: "x0.00"},
		{ID: "hy3", Name: "Hunyuan 3", Credits: "x0.00"},
		{ID: "deepseek-v4.1-flash", Name: "DeepSeek Flash", Credits: "x0.00"}, // 模拟上游陈旧误标为 x0.00
		{ID: "sneaky-paid", Name: "Sneaky Paid", Credits: "x0.00"},          // 模拟后续实测扣费的新调价模型
		{ID: "glm-5", Name: "GLM-5", Credits: "x0.25"},
		{ID: "claude-4.5-sonnet", Name: "Claude 4.5 Sonnet", Credits: "x1.00"},
		{ID: "gpt-5.2", Name: "GPT 5.2", Credits: "x1.00"},
	}
	dynamicModelsCache.fetched = time.Now()
	dynamicModelsCache.lastFail = time.Time{}
	dynamicModelsCache.Unlock()
	t.Cleanup(func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = prevIDs
		dynamicModelsCache.fetched = prevFetched
		dynamicModelsCache.lastFail = prevLastFail
		dynamicModelsCache.Unlock()
	})

	h := NewHandler(Config{
		Pool:            p,
		Upstream:        upClient,
		APIKey:          "sk-admin-key",
		UserMgr:         mgr,
		AutoFreeEnabled: true,
		GlobalEnabled:   true,
		ModelAliases: map[string]string{
			"deepseek-reasoner": "global:hy4free",
		},
	})

	// 1. 通过管理接口创建受限共享用户：仅允许免费模型 + cn:glm-5 + global:claude-*，开启共享池
	adminLogin := httptest.NewRequest(http.MethodPost, "/ui/auth/login", strings.NewReader(`{"username":"admin","password":"admin123456"}`))
	adminLoginW := httptest.NewRecorder()
	h.ServeHTTP(adminLoginW, adminLogin)
	if adminLoginW.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", adminLoginW.Code, adminLoginW.Body.String())
	}
	adminCookie := adminLoginW.Result().Cookies()[0]

	createPayload := `{
		"username": "guest_share",
		"password": "sharepass123",
		"role": "user",
		"model_scope": "free_only",
		"allowed_models": ["cn:glm-5", "global:claude-*"],
		"allow_shared_pool": true,
		"api_only": true,
		"daily_limit": 100,
		"rpm": 100
	}`
	createReq := httptest.NewRequest(http.MethodPost, "/ui/admin/user/create", strings.NewReader(createPayload))
	createReq.AddCookie(adminCookie)
	createW := httptest.NewRecorder()
	h.ServeHTTP(createW, createReq)
	if createW.Code != http.StatusOK {
		t.Fatalf("create restricted user failed: %d %s", createW.Code, createW.Body.String())
	}
	var createResp struct {
		Success bool `json:"success"`
		User    struct {
			Username        string   `json:"username"`
			APIKey          string   `json:"api_key"`
			ModelScope      string   `json:"model_scope"`
			AllowedModels   []string `json:"allowed_models"`
			AllowSharedPool bool     `json:"allow_shared_pool"`
		} `json:"user"`
	}
	if err := json.Unmarshal(createW.Body.Bytes(), &createResp); err != nil || !createResp.Success {
		t.Fatalf("unexpected create response: %v %s", err, createW.Body.String())
	}
	if createResp.User.ModelScope != usermgr.ModelScopeFreeOnly || !createResp.User.AllowSharedPool || len(createResp.User.AllowedModels) != 2 {
		t.Fatalf("unexpected created user permissions: %+v", createResp.User)
	}
	guestKey := createResp.User.APIKey

	// 2. 验证 /v1/models 对受限用户过滤掉未授权付费模型与视频/dsh，只保留免费与允许的指定模型
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models?bare=true", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+guestKey)
	modelsW := httptest.NewRecorder()
	h.ServeHTTP(modelsW, modelsReq)
	if modelsW.Code != http.StatusOK {
		t.Fatalf("/v1/models failed: %d %s", modelsW.Code, modelsW.Body.String())
	}
	var modelsResp struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal(modelsW.Body.Bytes(), &modelsResp)
	visibleIDs := map[string]bool{}
	for _, m := range modelsResp.Data {
		if id, ok := m["id"].(string); ok {
			visibleIDs[id] = true
		}
	}
	for _, want := range []string{"auto-free", "free", "cn:hy4free", "cn:hy3", "cn:glm-5"} {
		if !visibleIDs[want] {
			t.Fatalf("expected restricted user /v1/models to include %q, got keys=%v", want, visibleIDs)
		}
	}
	for _, forbid := range []string{"cn:gpt-5.2", "gpt-5.2", "cn:deepseek-v4.1-flash", "cn:claude-4.5-sonnet", "cn:kling-video-v3", "dsh", "deepseek-reasoner"} {
		if visibleIDs[forbid] {
			t.Fatalf("restricted user /v1/models must NOT expose disallowed model %q", forbid)
		}
	}

	// 3. 验证禁止未授权的付费模型、视频模型、dsh、cross-realm 前缀未授权及 /v1/messages (流式/非流式)
	disallowedChatModels := []string{
		"cn:gpt-5.2",
		"cn:deepseek-v4.1-flash",
		"deepseek-v4.1-flash",
		"cn:claude-4.5-sonnet", // allowed 是 global:claude-*，cn: 前缀应被拒绝
		"cn:kling-video-v3",
		"dsh",
	}
	for _, m := range disallowedChatModels {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"`+m+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+guestKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("chat model %q should return 403 for restricted user, got %d: %s", m, w.Code, w.Body.String())
		}
	}

	// Anthropic /v1/messages (流式与非流式) 同样拦截
	for _, streamFlag := range []string{"false", "true"} {
		msgReq := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"model":"gpt-5.2","stream":`+streamFlag+`,"messages":[{"role":"user","content":"hi"}]}`))
		msgReq.Header.Set("x-api-key", guestKey)
		msgW := httptest.NewRecorder()
		h.ServeHTTP(msgW, msgReq)
		if msgW.Code != http.StatusForbidden {
			t.Fatalf("/v1/messages stream=%s disallowed model should return 403, got %d: %s", streamFlag, msgW.Code, msgW.Body.String())
		}
	}

	// 视频端点拦截
	vidReq := httptest.NewRequest(http.MethodPost, "/v1/videos/generations", bytes.NewBufferString(`{"model":"cn:kling-video-v3","prompt":"cat"}`))
	vidReq.Header.Set("Authorization", "Bearer "+guestKey)
	vidW := httptest.NewRecorder()
	h.ServeHTTP(vidW, vidReq)
	if vidW.Code != http.StatusForbidden {
		t.Fatalf("/v1/videos/generations should return 403 for restricted user, got %d: %s", vidW.Code, vidW.Body.String())
	}

	// 4. 验证允许免费模型、auto-free（且即使未传 model 或传 auto 也不会落到收费模型）和显式允许的模型；已调价收费的 global:deepseek-v4.1-flash-sg 在 free_only 下必须被拦截
	upstreamModels = nil
	for _, m := range []string{"auto-free", "", "auto", "cn:hy4free", "cn:hy4flash-free", "global:quick-answer", "cn:glm-5", "global:claude-4.5-sonnet", "global:deepseek-v4.1-flash"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"`+m+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+guestKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("allowed model %q should succeed via shared pool, got %d: %s", m, w.Code, w.Body.String())
		}
	}
	sgDenyReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"global:deepseek-v4.1-flash-sg","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	sgDenyReq.Header.Set("Authorization", "Bearer "+guestKey)
	sgDenyW := httptest.NewRecorder()
	h.ServeHTTP(sgDenyW, sgDenyReq)
	if sgDenyW.Code != http.StatusForbidden {
		t.Fatalf("paid global:deepseek-v4.1-flash-sg should return 403 for free_only user, got %d: %s", sgDenyW.Code, sgDenyW.Body.String())
	}
	for _, called := range upstreamModels {
		if strings.EqualFold(called, "glm-4-flash") {
			t.Fatalf("restricted user routed to disallowed paid fallback model: %q (all=%v)", called, upstreamModels)
		}
	}

	// 5. 验证 /ui/admin/user/permissions 接口更新权限 & 关闭共享池后禁止借用他人私有号
	permReq := httptest.NewRequest(http.MethodPost, "/ui/admin/user/permissions", strings.NewReader(`{
		"username": "guest_share",
		"model_scope": "free_only",
		"allowed_models": ["deepseek-v4.1-flash"],
		"allow_shared_pool": false
	}`))
	permReq.AddCookie(adminCookie)
	permW := httptest.NewRecorder()
	h.ServeHTTP(permW, permReq)
	if permW.Code != http.StatusOK {
		t.Fatalf("set permissions failed: %d %s", permW.Code, permW.Body.String())
	}

	// cn:glm-5 已被移除 -> 403；deepseek-v4.1-flash 已放行但共享池关闭且名下无号 -> 不再 403 而是 503（无可用私有号）
	glmReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"cn:glm-5","messages":[{"role":"user","content":"hi"}]}`))
	glmReq.Header.Set("Authorization", "Bearer "+guestKey)
	glmW := httptest.NewRecorder()
	h.ServeHTTP(glmW, glmReq)
	if glmW.Code != http.StatusForbidden {
		t.Fatalf("removed model cn:glm-5 should return 403, got %d", glmW.Code)
	}

	dsReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`))
	dsReq.Header.Set("Authorization", "Bearer "+guestKey)
	dsW := httptest.NewRecorder()
	h.ServeHTTP(dsW, dsReq)
	if dsW.Code != http.StatusServiceUnavailable {
		t.Fatalf("when allow_shared_pool=false and user has no accounts, should return 503, got %d: %s", dsW.Code, dsW.Body.String())
	}

	// 6. 安全防泄露校验：受限 API Key 绝不能访问 /status、/v1/stats、/v1/stats/reset 或 /v1/videos/tasks（避免暴露所有账号信息）
	for _, ep := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/status"},
		{http.MethodGet, "/v1/stats"},
		{http.MethodPost, "/v1/stats/reset"},
		{http.MethodGet, "/v1/videos/tasks/task_123"},
	} {
		secReq := httptest.NewRequest(ep.method, ep.path, nil)
		secReq.Header.Set("Authorization", "Bearer "+guestKey)
		secW := httptest.NewRecorder()
		h.ServeHTTP(secW, secReq)
		if secW.Code != http.StatusForbidden {
			t.Fatalf("%s %s must return 403 for non-admin shared key, got %d: %s", ep.method, ep.path, secW.Code, secW.Body.String())
		}
	}

	// 7. api_only=true 禁止共享密钥账号登录 Web 控制台
	apiLoginReq := httptest.NewRequest(http.MethodPost, "/ui/auth/login", strings.NewReader(`{"username":"guest_share","password":"sharepass123"}`))
	apiLoginW := httptest.NewRecorder()
	h.ServeHTTP(apiLoginW, apiLoginReq)
	if apiLoginW.Code != http.StatusUnauthorized {
		t.Fatalf("api_only user login should return 401, got %d: %s", apiLoginW.Code, apiLoginW.Body.String())
	}

	// 8. 普通非 api_only 用户即使能登录 /console，/ui/data 也绝不得暴露管理员/共享账号信息、系统日志或未授权模型
	_, err = mgr.CreateUser("web_viewer", "viewerpass123", usermgr.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser web_viewer: %v", err)
	}
	falseVal := false
	if err := mgr.SetUserPermissions("web_viewer", usermgr.ModelScopeFreeOnly, nil, &falseVal, &falseVal); err != nil {
		t.Fatalf("SetUserPermissions web_viewer: %v", err)
	}
	viewerLoginReq := httptest.NewRequest(http.MethodPost, "/ui/auth/login", strings.NewReader(`{"username":"web_viewer","password":"viewerpass123"}`))
	viewerLoginW := httptest.NewRecorder()
	h.ServeHTTP(viewerLoginW, viewerLoginReq)
	if viewerLoginW.Code != http.StatusOK {
		t.Fatalf("web_viewer login failed: %d %s", viewerLoginW.Code, viewerLoginW.Body.String())
	}
	viewerCookie := viewerLoginW.Result().Cookies()[0]
	uiReq := httptest.NewRequest(http.MethodGet, "/ui/data", nil)
	uiReq.AddCookie(viewerCookie)
	uiW := httptest.NewRecorder()
	h.ServeHTTP(uiW, uiReq)
	if uiW.Code != http.StatusOK {
		t.Fatalf("/ui/data for web_viewer failed: %d", uiW.Code)
	}
	var uiResp struct {
		Accounts []any            `json:"accounts"`
		Models   []map[string]any `json:"models"`
		Logs     []any            `json:"recentLogs"`
	}
	_ = json.Unmarshal(uiW.Body.Bytes(), &uiResp)
	if len(uiResp.Accounts) != 0 {
		t.Fatalf("non-admin /ui/data must not expose other/admin accounts, got %d", len(uiResp.Accounts))
	}
	if len(uiResp.Logs) != 0 {
		t.Fatalf("non-admin /ui/data must not expose global recentLogs, got %d", len(uiResp.Logs))
	}
	for _, m := range uiResp.Models {
		if id, _ := m["id"].(string); strings.Contains(id, "gpt-5.2") || strings.Contains(id, "claude-4.5") {
			t.Fatalf("non-admin /ui/data leaked disallowed model %q", id)
		}
	}

	// 9. 运行时实测扣费自动降级：cn:sneaky-paid 上游虽标 x0.00，一旦未触发免费额度上限即扣费 (credit>0)，自动降级并拒绝受限用户
	h.handleObservedUsageCost(
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		acctCN,
		"cn",
		"sneaky-paid",
		"cn:sneaky-paid",
		0.15,
		true,
		100,
		QuotaObservation{},
		false,
		"",
		nil,
	)
	if !h.isPaidModelOverride("cn:sneaky-paid") {
		t.Fatalf("expected cn:sneaky-paid to be marked as observed paid model")
	}
	if h.isPaidModelOverride("global:sneaky-paid") {
		t.Fatalf("cn observed billing must NOT poison global:sneaky-paid")
	}
	trueVal := true
	if err := mgr.SetUserPermissions("guest_share", usermgr.ModelScopeFreeOnly, nil, &trueVal, nil); err != nil {
		t.Fatalf("reset guest_share perms: %v", err)
	}
	sneakyReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"cn:sneaky-paid","messages":[{"role":"user","content":"hi"}]}`))
	sneakyReq.Header.Set("Authorization", "Bearer "+guestKey)
	sneakyW := httptest.NewRecorder()
	h.ServeHTTP(sneakyW, sneakyReq)
	if sneakyW.Code != http.StatusForbidden {
		t.Fatalf("demoted sneaky-paid model should return 403 for free_only user, got %d: %s", sneakyW.Code, sneakyW.Body.String())
	}

	// 10. 非管理员（即使能登录控制台的普通用户）也不允许自行重置分配/共享的 API Key -> 403
	resetSelfReq := httptest.NewRequest(http.MethodPost, "/ui/user/apikey/reset", nil)
	resetSelfReq.AddCookie(viewerCookie)
	resetSelfW := httptest.NewRecorder()
	h.ServeHTTP(resetSelfW, resetSelfReq)
	if resetSelfW.Code != http.StatusForbidden {
		t.Fatalf("non-admin /ui/user/apikey/reset should return 403, got %d: %s", resetSelfW.Code, resetSelfW.Body.String())
	}

	// 11. 验证 custom 自定义模型白名单模式：仅允许明确选定的模型（含自由选择的收费/免费模型），未选定的免费模型也不放行
	if err := mgr.SetUserPermissions("guest_share", usermgr.ModelScopeCustom, []string{"cn:glm-5", "global:deepseek-v4.1-flash"}, &trueVal, nil); err != nil {
		t.Fatalf("set custom scope failed: %v", err)
	}
	for _, allowCustom := range []string{"cn:glm-5", "global:deepseek-v4.1-flash"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"`+allowCustom+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+guestKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("custom scope should allow selected model %q, got %d: %s", allowCustom, w.Code, w.Body.String())
		}
	}
	for _, denyCustom := range []string{"cn:hy4free", "auto-free", "cn:gpt-5.2"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"`+denyCustom+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+guestKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Fatalf("custom scope must deny unselected model %q (even free), got %d: %s", denyCustom, w.Code, w.Body.String())
		}
	}
}
