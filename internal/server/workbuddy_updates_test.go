package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
	"workbuddy2api/internal/usermgr"
)

func TestWorkBuddyUpdates_ImagesResponsesCountTokensAndGzip(t *testing.T) {
	dir := t.TempDir()
	mgr, err := usermgr.New(filepath.Join(dir, "users.json"), "admin123456", "sk-admin")
	if err != nil {
		t.Fatalf("usermgr.New: %v", err)
	}
	guest, err := mgr.CreateUser("img_guest", "pass123456", usermgr.RoleUser)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	trueVal := true
	if err := mgr.SetUserPermissions("img_guest", usermgr.ModelScopeFreeOnly, nil, &trueVal, &trueVal); err != nil {
		t.Fatalf("SetUserPermissions: %v", err)
	}

	p := pool.New("")
	cnAcct := &auth.Auth{UID: "cn-u1", Nickname: "CN1", Domain: "www.codebuddy.cn", AccessToken: "tok-cn", ExpiresAt: 9999999999}
	cnAcct.SetRealm("cn")
	p.Add(cnAcct)

	var lastImagePath string
	var lastImageReq map[string]any
	var lastChatGzipped bool
	var lastChatBody map[string]any

	fakeUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/images/generations", "/v2/images/edits":
			lastImagePath = r.URL.Path
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &lastImageReq)
			writeJSON(w, http.StatusOK, map[string]any{
				"code":       0,
				"msg":        "ok",
				"request_id": "req_img_1",
				"data": map[string]any{
					"created": 1765780000,
					"data": []map[string]any{
						{"b64_json": "aGVsbG8=", "revised_prompt": "cat"},
					},
					"usage": map[string]any{"credit": 0.5},
				},
			})
		case "/v2/chat/completions":
			var raw []byte
			if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
				lastChatGzipped = true
				gz, gzErr := gzip.NewReader(r.Body)
				if gzErr != nil {
					t.Fatalf("gzip.NewReader: %v", gzErr)
				}
				raw, _ = io.ReadAll(gz)
				_ = gz.Close()
			} else {
				lastChatGzipped = false
				raw, _ = io.ReadAll(r.Body)
			}
			_ = json.Unmarshal(raw, &lastChatBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"think \",\"content\":\"hello\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\" world\"}}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeUp.Close()

	up := upstream.New()
	up.ChatBaseCN = fakeUp.URL
	up.BillingBaseCN = fakeUp.URL
	up.HTTP = fakeUp.Client()
	up.ChatHTTP = fakeUp.Client()
	up.GzipMinBytes = 512 // 测试阈值验证 gzip 压缩出站

	h := NewHandler(Config{
		Pool:            p,
		Upstream:        up,
		APIKey:          "sk-admin",
		UserMgr:         mgr,
		AutoFreeEnabled: true,
	})

	// 1. 受限用户未获准使用生图模型 -> 403；授权后 -> 200
	imgReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{"prompt":"cute orange cat"}`))
	imgReq.Header.Set("Authorization", "Bearer "+guest.APIKey)
	imgW := httptest.NewRecorder()
	h.ServeHTTP(imgW, imgReq)
	if imgW.Code != http.StatusForbidden {
		t.Fatalf("unpermitted guest image gen should return 403, got %d: %s", imgW.Code, imgW.Body.String())
	}

	adminImgReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{"prompt":"cute orange cat","size":"1024x1024","n":1}`))
	adminImgReq.Header.Set("Authorization", "Bearer sk-admin")
	adminImgW := httptest.NewRecorder()
	h.ServeHTTP(adminImgW, adminImgReq)
	if adminImgW.Code != http.StatusOK {
		t.Fatalf("admin image gen failed: %d %s", adminImgW.Code, adminImgW.Body.String())
	}
	if lastImagePath != "/v2/images/generations" || lastImageReq["model"] != "hunyuan-image-v3.0" {
		t.Fatalf("unexpected upstream image call: path=%s req=%v", lastImagePath, lastImageReq)
	}

	// 2. multipart/form-data /v1/images/edits 支持
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("prompt", "add sunglasses")
	fw, _ := mw.CreateFormFile("image", "cat.png")
	_, _ = fw.Write([]byte{137, 80, 78, 71, 13, 10, 26, 10})
	_ = mw.Close()
	editReq := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &mpBuf)
	editReq.Header.Set("Content-Type", mw.FormDataContentType())
	editReq.Header.Set("Authorization", "Bearer sk-admin")
	editW := httptest.NewRecorder()
	h.ServeHTTP(editW, editReq)
	if editW.Code != http.StatusOK {
		t.Fatalf("image edit failed: %d %s", editW.Code, editW.Body.String())
	}
	if lastImagePath != "/v2/images/edits" || lastImageReq["model"] != "hunyuan-image-v2.0-general-edit" {
		t.Fatalf("unexpected upstream image edit call: path=%s req=%v", lastImagePath, lastImageReq)
	}
	imgVal, _ := lastImageReq["image"].(string)
	if !strings.HasPrefix(imgVal, "data:image/png;base64,") {
		t.Fatalf("expected data URL image in edits, got %q", imgVal)
	}

	// 3. /v1/messages/count_tokens 校验
	ctReq := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewBufferString(`{"model":"cn:hy4free","system":"be helpful","messages":[{"role":"user","content":"你好世界 hello"}]}`))
	ctReq.Header.Set("x-api-key", guest.APIKey)
	ctW := httptest.NewRecorder()
	h.ServeHTTP(ctW, ctReq)
	if ctW.Code != http.StatusOK {
		t.Fatalf("count_tokens failed: %d %s", ctW.Code, ctW.Body.String())
	}
	var ctResp struct {
		InputTokens int `json:"input_tokens"`
	}
	_ = json.Unmarshal(ctW.Body.Bytes(), &ctResp)
	if ctResp.InputTokens <= 0 {
		t.Fatalf("expected positive input_tokens, got %+v", ctResp)
	}

	// 4. /v1/responses 非流式 + reasoning.effort="none" 关闭思考 + gzip 大请求压缩
	longInput := strings.Repeat("workbuddy-context-", 40)
	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{
		"model":"cn:deepseek-v4.1-flash",
		"instructions":"sys",
		"input":"`+longInput+`",
		"reasoning":{"effort":"none"},
		"stream":false
	}`))
	respReq.Header.Set("Authorization", "Bearer sk-admin")
	respW := httptest.NewRecorder()
	h.ServeHTTP(respW, respReq)
	if respW.Code != http.StatusOK {
		t.Fatalf("non-stream /v1/responses failed: %d %s", respW.Code, respW.Body.String())
	}
	if !lastChatGzipped {
		t.Fatalf("expected large payload >=512B to use Content-Encoding: gzip")
	}
	thMap, _ := lastChatBody["thinking"].(map[string]any)
	if typ, _ := thMap["type"].(string); typ != "disabled" {
		t.Fatalf("expected reasoning.effort=none to set thinking.type=disabled, got %+v", lastChatBody["thinking"])
	}
	var respObj map[string]any
	_ = json.Unmarshal(respW.Body.Bytes(), &respObj)
	if respObj["object"] != "response" || respObj["output_text"] != "hello world" {
		t.Fatalf("unexpected non-stream response object: %s", respW.Body.String())
	}

	// 5. /v1/responses 流式 SSE 输出
	streamReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"cn:hy4free","input":"hi","stream":true}`))
	streamReq.Header.Set("Authorization", "Bearer sk-admin")
	streamW := httptest.NewRecorder()
	h.ServeHTTP(streamW, streamReq)
	if streamW.Code != http.StatusOK {
		t.Fatalf("stream /v1/responses failed: %d %s", streamW.Code, streamW.Body.String())
	}
	sseText := streamW.Body.String()
	for _, ev := range []string{"event: response.created", "event: response.reasoning_summary_text.delta", "event: response.output_text.delta", "event: response.completed"} {
		if !strings.Contains(sseText, ev) {
			t.Fatalf("missing SSE event %q in /v1/responses stream:\n%s", ev, sseText)
		}
	}
}
