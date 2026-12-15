package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"workbuddy2api/internal/logfmt"
	"workbuddy2api/internal/upstream"
)

// isImageModel 判断给定模型名称是否属于文生图 / 图生图模型。
func isImageModel(model string) bool {
	m := strings.ToLower(stripModelRealmPrefix(model))
	return strings.HasPrefix(m, "hunyuan-image") ||
		strings.HasPrefix(m, "dall-e") ||
		strings.HasPrefix(m, "gpt-image") ||
		strings.Contains(m, "image-edit") ||
		strings.Contains(m, "text-to-image")
}

func (h *Handler) imageGenerations(w http.ResponseWriter, r *http.Request) {
	h.handleImageRequest(w, r, false)
}

func (h *Handler) imageEdits(w http.ResponseWriter, r *http.Request) {
	h.handleImageRequest(w, r, true)
}

func parseClientImageRequest(r *http.Request, isEdit bool) (upstream.ImageGenRequest, error) {
	var out upstream.ImageGenRequest
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			return out, err
		}
		out.Model = strings.TrimSpace(r.FormValue("model"))
		out.Prompt = r.FormValue("prompt")
		out.Size = strings.TrimSpace(r.FormValue("size"))
		out.ResponseFormat = strings.TrimSpace(r.FormValue("response_format"))
		out.Quality = strings.TrimSpace(r.FormValue("quality"))
		out.Style = strings.TrimSpace(r.FormValue("style"))
		out.Background = strings.TrimSpace(r.FormValue("background"))
		out.InputFidelity = strings.TrimSpace(r.FormValue("input_fidelity"))
		if nStr := strings.TrimSpace(r.FormValue("n")); nStr != "" {
			var n int
			_ = json.Unmarshal([]byte(nStr), &n)
			out.N = n
		}
		if r.MultipartForm != nil {
			for _, field := range []string{"image", "image[]"} {
				for _, fh := range r.MultipartForm.File[field] {
					f, err := fh.Open()
					if err != nil {
						continue
					}
					raw, _ := io.ReadAll(io.LimitReader(f, 20<<20))
					_ = f.Close()
					if len(raw) == 0 {
						continue
					}
					mime := fh.Header.Get("Content-Type")
					if !strings.HasPrefix(strings.ToLower(mime), "image/") {
						mime = http.DetectContentType(raw)
					}
					if !strings.HasPrefix(strings.ToLower(mime), "image/") {
						mime = "image/png"
					}
					out.Image = append(out.Image, "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(raw))
				}
			}
		}
		if imgForm := strings.TrimSpace(r.FormValue("image")); imgForm != "" && len(out.Image) == 0 {
			out.Image = append(out.Image, imgForm)
		}
		return out, nil
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return out, err
	}
	var payload struct {
		Model          string          `json:"model"`
		Prompt         string          `json:"prompt"`
		Size           string          `json:"size"`
		N              int             `json:"n"`
		ResponseFormat string          `json:"response_format"`
		Quality        string          `json:"quality"`
		Style          string          `json:"style"`
		Background     string          `json:"background"`
		Image          json.RawMessage `json:"image"`
		ImageURL       string          `json:"image_url"`
		InputFidelity  string          `json:"input_fidelity"`
		Footnote       any             `json:"footnote"`
		Revise         any             `json:"revise"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return out, err
	}
	out.Model = strings.TrimSpace(payload.Model)
	out.Prompt = payload.Prompt
	out.Size = strings.TrimSpace(payload.Size)
	out.N = payload.N
	out.ResponseFormat = strings.TrimSpace(payload.ResponseFormat)
	out.Quality = strings.TrimSpace(payload.Quality)
	out.Style = strings.TrimSpace(payload.Style)
	out.Background = strings.TrimSpace(payload.Background)
	out.InputFidelity = strings.TrimSpace(payload.InputFidelity)
	out.Footnote = payload.Footnote
	out.Revise = payload.Revise

	if len(payload.Image) > 0 && string(payload.Image) != "null" {
		var single string
		if err := json.Unmarshal(payload.Image, &single); err == nil {
			if strings.TrimSpace(single) != "" {
				out.Image = append(out.Image, strings.TrimSpace(single))
			}
		} else {
			var multi []string
			if err := json.Unmarshal(payload.Image, &multi); err == nil {
				for _, im := range multi {
					if strings.TrimSpace(im) != "" {
						out.Image = append(out.Image, strings.TrimSpace(im))
					}
				}
			}
		}
	}
	if len(out.Image) == 0 && strings.TrimSpace(payload.ImageURL) != "" {
		out.Image = append(out.Image, strings.TrimSpace(payload.ImageURL))
	}
	if out.Model == "" {
		if isEdit {
			out.Model = "hunyuan-image-v2.0-general-edit"
		} else {
			out.Model = "hunyuan-image-v3.0"
		}
	}
	return out, nil
}

func (h *Handler) handleImageRequest(w http.ResponseWriter, r *http.Request, isEdit bool) {
	req, err := parseClientImageRequest(r, isEdit)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid image request: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "prompt is required")
		return
	}
	if req.Model == "" {
		if isEdit {
			req.Model = "hunyuan-image-v2.0-general-edit"
		} else {
			req.Model = "hunyuan-image-v3.0"
		}
	}

	reqUser := requestUser(r)
	if !h.isUserModelAllowed(reqUser, req.Model) {
		writeOpenAIError(w, http.StatusForbidden, "model_not_allowed", modelAccessDeniedMessage(req.Model))
		return
	}

	if h.cfg.Pool == nil || h.cfg.Upstream == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "upstream pool unavailable")
		return
	}

	realm, bareModel := h.resolveModelWithAliases(req.Model)
	req.Model = bareModel
	reqOwner := effectiveReqOwner(r)
	clientIP := upstream.ExtractClientIP(r)

	tried := make(map[string]bool)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		acct := h.cfg.Pool.PickHealthyOnlyExcludingForRealmAndOwner(tried, bareModel, realm, reqOwner)
		if acct == nil && attempt == 0 {
			acct = h.cfg.Pool.PickExcludingForRealmAndOwner(tried, bareModel, realm, reqOwner)
		}
		if acct == nil {
			break
		}
		tried[acct.UID] = true
		reqID := fmt.Sprintf("img-%d", time.Now().UnixNano())
		endInFlight := h.inFlightTracker.Begin(reqID, bareModel, acct.UID, acct.Nickname, false, r.RemoteAddr, reqOwner)

		res, status, rawResp, upErr := h.cfg.Upstream.GenerateImage(r.Context(), acct, &req, isEdit, clientIP)
		endInFlight()
		if upErr != nil {
			lastErr = upErr
			if ue, ok := upErr.(*upstream.Error); ok {
				h.applyErrorPolicy(acct.UID, ue.Kind, string(rawResp), bareModel, ue)
				if status == http.StatusTooManyRequests || status >= 500 || status == http.StatusPaymentRequired || status == http.StatusUnauthorized || status == http.StatusForbidden {
					continue
				}
			}
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", upErr.Error())
			return
		}

		if res.Usage.Credit > 0 {
			h.cfg.Pool.NoteModelCost(acct.UID, bareModel, res.Usage.Credit, res.Usage.TotalTokens)
			if reqUser != nil && h.cfg.UserMgr != nil {
				cost := int64(res.Usage.Credit)
				if cost <= 0 {
					cost = 1
				}
				h.cfg.UserMgr.DeductDailyCredit(reqUser.APIKey, cost)
			}
		}

		created := res.Created
		if created <= 0 {
			created = time.Now().Unix()
		}
		log.Printf("INFO: [images] acct=%s model=%s edit=%v items=%d credit=%.4f",
			logfmt.Label(acct.UID, acct.Nickname), bareModel, isEdit, len(res.Items), res.Usage.Credit)

		writeJSON(w, http.StatusOK, map[string]any{
			"created": created,
			"data":    res.Items,
			"usage":   res.Usage,
		})
		return
	}

	errMsg := "no available accounts for image generation"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	status := http.StatusServiceUnavailable
	if lastErr != nil {
		status = http.StatusBadGateway
	}
	writeOpenAIError(w, status, "api_error", errMsg)
}
