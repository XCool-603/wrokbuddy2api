// images.go 封装 WorkBuddy / CodeBuddy 官方文生图与图生图上游请求 (/v2/images/generations & /v2/images/edits)。
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/session"
)

// ImageGenRequest 上游生图 / 修图请求载荷。
type ImageGenRequest struct {
	Model          string   `json:"model,omitempty"`
	Prompt         string   `json:"prompt"`
	Size           string   `json:"size,omitempty"`
	N              int      `json:"n,omitempty"`
	ResponseFormat string   `json:"response_format,omitempty"`
	Quality        string   `json:"quality,omitempty"`
	Style          string   `json:"style,omitempty"`
	Background     string   `json:"background,omitempty"`
	Image          []string `json:"image,omitempty"`
	InputFidelity  string   `json:"input_fidelity,omitempty"`
	Footnote       any      `json:"footnote,omitempty"`
	Revise         any      `json:"revise,omitempty"`
}

// ImageResultItem 单张生成结果（兼容 OpenAI b64_json / url）。
type ImageResultItem struct {
	B64JSON       string `json:"b64_json,omitempty"`
	URL           string `json:"url,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

// ImageUsage 生图用量与扣费反馈。
type ImageUsage struct {
	Credit       float64 `json:"credit,omitempty"`
	PromptTokens int     `json:"prompt_tokens,omitempty"`
	TotalTokens  int     `json:"total_tokens,omitempty"`
}

// ImageUpstreamResponse 解析后的生图响应（统一上游封装层或扁平 OpenAI 形态）。
type ImageUpstreamResponse struct {
	Code      int               `json:"code"`
	Msg       string            `json:"msg"`
	RequestID string            `json:"request_id"`
	Created   int64             `json:"created,omitempty"`
	Items     []ImageResultItem `json:"data,omitempty"`
	Usage     ImageUsage        `json:"usage,omitempty"`
}

// GenerateImage 向上游发起 /v2/images/generations 或 /v2/images/edits 请求。
func (c *Client) GenerateImage(ctx context.Context, a *auth.Auth, req *ImageGenRequest, isEdit bool, clientIP string) (*ImageUpstreamResponse, int, []byte, error) {
	if a == nil {
		return nil, 0, nil, fmt.Errorf("no account available for image generation")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	reqCopy := *req
	model := strings.TrimSpace(reqCopy.Model)
	if model == "" {
		if isEdit {
			model = "hunyuan-image-v2.0-general-edit"
		} else {
			model = "hunyuan-image-v3.0"
		}
	}
	reqCopy.Model = model
	if strings.TrimSpace(reqCopy.Size) == "" {
		reqCopy.Size = "1024x1024"
	}
	if reqCopy.N <= 0 {
		reqCopy.N = 1
	}

	// 按官方 WorkBuddy ImageService 分支规则归一化字段（hunyuan-* vs gpt/openai）。
	lowerModel := strings.ToLower(model)
	payloadMap := map[string]any{
		"model":  model,
		"prompt": reqCopy.Prompt,
		"size":   reqCopy.Size,
		"n":      reqCopy.N,
	}
	isHunyuan := strings.HasPrefix(lowerModel, "hunyuan-")
	isGemini := strings.HasPrefix(lowerModel, "gemini-")
	if !isHunyuan && !isGemini {
		if reqCopy.ResponseFormat != "" {
			payloadMap["response_format"] = reqCopy.ResponseFormat
		} else {
			payloadMap["response_format"] = "b64_json"
		}
		if reqCopy.Quality != "" {
			payloadMap["quality"] = reqCopy.Quality
		}
		if reqCopy.Style != "" {
			payloadMap["style"] = reqCopy.Style
		}
		if reqCopy.Background != "" {
			payloadMap["background"] = reqCopy.Background
		}
	} else if isHunyuan {
		if reqCopy.Footnote != nil {
			payloadMap["footnote"] = reqCopy.Footnote
		}
		if reqCopy.Revise != nil {
			payloadMap["revise"] = reqCopy.Revise
		}
	}
	if len(reqCopy.Image) > 0 {
		if len(reqCopy.Image) == 1 {
			payloadMap["image"] = reqCopy.Image[0]
		} else {
			payloadMap["image"] = reqCopy.Image
		}
	}
	if reqCopy.InputFidelity != "" {
		payloadMap["input_fidelity"] = reqCopy.InputFidelity
	}

	bodyBytes, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("marshal image request failed: %w", err)
	}

	path := "/v2/images/generations"
	if isEdit {
		path = "/v2/images/edits"
	}

	candidates := []string{c.chatBase(a) + path}
	if bb := c.billingBase(a); bb != "" && bb != c.chatBase(a) {
		candidates = append(candidates, bb+path)
	}

	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 120 * time.Second}
	}

	meta := ChatMeta{
		ConversationID:        session.NewUUID(),
		ConversationRequestID: session.NewMessageID(),
	}

	for idx, fullURL := range candidates {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fullURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, 0, nil, err
		}
		c.ChatHeaders(httpReq, a, clientIP, meta)
		httpReq.Header.Set("Accept", "application/json")
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(httpReq)
		if err != nil {
			return nil, 0, nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, 0, nil, fmt.Errorf("read image response failed: %w", rerr)
		}
		if resp.StatusCode == http.StatusNotFound && idx < len(candidates)-1 {
			continue
		}
		if resp.StatusCode >= 400 {
			kind := Classify(resp.StatusCode, string(raw))
			ue := &Error{Kind: kind, Status: resp.StatusCode, Msg: truncate(string(raw), 300)}
			if d, ok := ParseRetryAfter(resp.Header); ok {
				ue.RetryAfter = d
			}
			return nil, resp.StatusCode, raw, ue
		}

		// 先按 WorkBuddy 网关信封 {code, msg, request_id, data: {data: [...], usage: {...}}} 解包
		var env struct {
			Code      int    `json:"code"`
			Msg       string `json:"msg"`
			RequestID string `json:"request_id"`
			Data      struct {
				Created int64             `json:"created"`
				Data    []ImageResultItem `json:"data"`
				Usage   ImageUsage        `json:"usage"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err == nil && (len(env.Data.Data) > 0 || env.Code != 0) {
			if env.Code != 0 {
				return nil, http.StatusBadGateway, raw, fmt.Errorf("upstream image error (code %d): %s (request_id: %s)", env.Code, env.Msg, env.RequestID)
			}
			return &ImageUpstreamResponse{
				Code:      env.Code,
				Msg:       env.Msg,
				RequestID: env.RequestID,
				Created:   env.Data.Created,
				Items:     env.Data.Data,
				Usage:     env.Data.Usage,
			}, resp.StatusCode, raw, nil
		}

		// 回落直接 OpenAI 扁平响应 {created, data: [...], usage: {...}}
		var flat ImageUpstreamResponse
		if err := json.Unmarshal(raw, &flat); err != nil {
			return nil, resp.StatusCode, raw, fmt.Errorf("decode image response failed: %w", err)
		}
		if len(flat.Items) == 0 {
			return nil, resp.StatusCode, raw, fmt.Errorf("upstream returned empty image data: %s", truncate(string(raw), 240))
		}
		return &flat, resp.StatusCode, raw, nil
	}

	return nil, http.StatusNotFound, nil, fmt.Errorf("upstream image endpoint unavailable")
}
