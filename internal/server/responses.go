package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"workbuddy2api/internal/session"
)

// openAIResponsesRequest OpenAI Responses API (/v1/responses) 入站结构。
type openAIResponsesRequest struct {
	Model           string          `json:"model"`
	Instructions    string          `json:"instructions,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	Tools           json.RawMessage `json:"tools,omitempty"`
	ToolChoice      any             `json:"tool_choice,omitempty"`
	MaxOutputTokens int             `json:"max_output_tokens,omitempty"`
	Temperature     *float64        `json:"temperature,omitempty"`
	TopP            *float64        `json:"top_p,omitempty"`
	PromptCacheKey  string          `json:"prompt_cache_key,omitempty"`
	Stream          bool            `json:"stream,omitempty"`
	Reasoning       *struct {
		Effort  string `json:"effort,omitempty"`
		Summary string `json:"summary,omitempty"`
	} `json:"reasoning,omitempty"`
}

func flattenResponsesContent(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return string(raw)
	}
	parts := make([]map[string]any, 0, len(arr))
	allText := true
	var sb strings.Builder
	for _, p := range arr {
		pType, _ := p["type"].(string)
		switch pType {
		case "input_text", "output_text", "text", "":
			txt, _ := p["text"].(string)
			parts = append(parts, map[string]any{"type": "text", "text": txt})
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(txt)
		case "input_image", "image_url":
			allText = false
			var u string
			if us, ok := p["image_url"].(string); ok {
				u = us
			} else if um, ok := p["image_url"].(map[string]any); ok {
				u, _ = um["url"].(string)
			}
			if u != "" {
				parts = append(parts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": u},
				})
			}
		default:
			allText = false
			parts = append(parts, p)
		}
	}
	if allText {
		return sb.String()
	}
	return parts
}

func responsesToChatPayload(req openAIResponsesRequest, effectiveModel string) map[string]any {
	var messages []map[string]any
	if strings.TrimSpace(req.Instructions) != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": req.Instructions,
		})
	}

	if len(req.Input) > 0 && string(req.Input) != "null" {
		var inputStr string
		if err := json.Unmarshal(req.Input, &inputStr); err == nil {
			messages = append(messages, map[string]any{
				"role":    "user",
				"content": inputStr,
			})
		} else {
			var items []map[string]any
			if err := json.Unmarshal(req.Input, &items); err == nil {
				for _, item := range items {
					itType, _ := item["type"].(string)
					switch itType {
					case "function_call":
						callID, _ := item["call_id"].(string)
						if callID == "" {
							callID, _ = item["id"].(string)
						}
						if callID == "" {
							callID = "call_" + session.NewMessageID()[:12]
						}
						name, _ := item["name"].(string)
						args := "{}"
						if as, ok := item["arguments"].(string); ok {
							args = as
						} else if item["arguments"] != nil {
							if b, e := json.Marshal(item["arguments"]); e == nil {
								args = string(b)
							}
						}
						messages = append(messages, map[string]any{
							"role":    "assistant",
							"content": nil,
							"tool_calls": []map[string]any{
								{
									"id":   callID,
									"type": "function",
									"function": map[string]any{
										"name":      name,
										"arguments": args,
									},
								},
							},
						})
					case "function_call_output":
						callID, _ := item["call_id"].(string)
						outStr := ""
						if os, ok := item["output"].(string); ok {
							outStr = os
						} else if item["output"] != nil {
							if b, e := json.Marshal(item["output"]); e == nil {
								outStr = string(b)
							}
						}
						messages = append(messages, map[string]any{
							"role":         "tool",
							"tool_call_id": callID,
							"content":      outStr,
						})
					default:
						role, _ := item["role"].(string)
						if role == "" {
							role = "user"
						}
						var contentRaw json.RawMessage
						if b, e := json.Marshal(item["content"]); e == nil {
							contentRaw = b
						}
						messages = append(messages, map[string]any{
							"role":    role,
							"content": flattenResponsesContent(contentRaw),
						})
					}
				}
			}
		}
	}

	payload := map[string]any{
		"model":    effectiveModel,
		"messages": messages,
		"stream":   req.Stream,
	}
	if req.MaxOutputTokens > 0 {
		payload["max_tokens"] = req.MaxOutputTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		payload["top_p"] = *req.TopP
	}
	if req.PromptCacheKey != "" {
		payload["prompt_cache_key"] = req.PromptCacheKey
	}
	if req.Reasoning != nil && req.Reasoning.Effort != "" {
		payload["reasoning_effort"] = req.Reasoning.Effort
	}
	if len(req.Tools) > 0 && string(req.Tools) != "null" {
		var rawTools []map[string]any
		if err := json.Unmarshal(req.Tools, &rawTools); err == nil && len(rawTools) > 0 {
			convTools := make([]map[string]any, 0, len(rawTools))
			for _, t := range rawTools {
				if _, hasFn := t["function"]; hasFn {
					convTools = append(convTools, t)
					continue
				}
				name, _ := t["name"].(string)
				desc, _ := t["description"].(string)
				params := t["parameters"]
				if params == nil {
					params = map[string]any{"type": "object", "properties": map[string]any{}}
				}
				convTools = append(convTools, map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        name,
						"description": desc,
						"parameters":  params,
					},
				})
			}
			payload["tools"] = convTools
		}
	}
	if req.ToolChoice != nil {
		payload["tool_choice"] = req.ToolChoice
	}
	return payload
}

// responsesHandler 处理 OpenAI Responses API (POST /v1/responses)。
func (h *Handler) responsesHandler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body: "+err.Error())
		return
	}
	var req openAIResponsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON: "+err.Error())
		return
	}

	reqUser := requestUser(r)
	effectiveModel := h.normalizeModelForUser(reqUser, req.Model)
	if !h.isUserModelAllowed(reqUser, effectiveModel) {
		writeOpenAIError(w, http.StatusForbidden, "model_not_allowed", modelAccessDeniedMessage(req.Model))
		return
	}

	chatPayload := responsesToChatPayload(req, effectiveModel)
	chatBytes, err := json.Marshal(chatPayload)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to marshal internal payload")
		return
	}

	internalReq := r.Clone(r.Context())
	internalReq.Body = io.NopCloser(bytes.NewReader(chatBytes))
	internalReq.ContentLength = int64(len(chatBytes))

	if !req.Stream {
		rec := httptest.NewRecorder()
		h.chatCompletions(rec, internalReq)
		if rec.Code != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		var comp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &comp); err != nil {
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "failed to parse chat response")
			return
		}
		respObj := chatCompletionToResponsesObj(comp, req.Model)
		writeJSON(w, http.StatusOK, respObj)
		return
	}

	sw := &responsesStreamWriter{
		origW:          w,
		header:         make(http.Header),
		requestedModel: req.Model,
		respID:         "resp_" + session.NewMessageID()[:16],
		msgItemID:      "msg_" + session.NewMessageID()[:16],
		createdAt:      time.Now().Unix(),
		tools:          make(map[int]*respStreamTool),
	}
	h.chatCompletions(sw, internalReq)
	sw.finish()
}

func chatCompletionToResponsesObj(comp map[string]any, requestedModel string) map[string]any {
	modelName := requestedModel
	if modelName == "" {
		if m, ok := comp["model"].(string); ok && m != "" {
			modelName = m
		} else {
			modelName = "workbuddy"
		}
	}
	output := make([]map[string]any, 0, 3)
	var textAcc string
	var toolCalls []any

	if choices, ok := comp["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				if rc, ok := msg["reasoning_content"].(string); ok && rc != "" {
					output = append(output, map[string]any{
						"id":      "rs_" + session.NewMessageID()[:12],
						"type":    "reasoning",
						"summary": []map[string]any{{"type": "summary_text", "text": rc}},
					})
				}
				if c, ok := msg["content"].(string); ok {
					textAcc = c
				}
				if tcs, ok := msg["tool_calls"].([]any); ok {
					toolCalls = tcs
				}
			}
		}
	}

	if textAcc != "" || len(toolCalls) == 0 {
		output = append(output, map[string]any{
			"id":     "msg_" + session.NewMessageID()[:12],
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": textAcc, "annotations": []any{}},
			},
		})
	}
	for _, rawTC := range toolCalls {
		tc, ok := rawTC.(map[string]any)
		if !ok {
			continue
		}
		callID, _ := tc["id"].(string)
		if callID == "" {
			callID = "call_" + session.NewMessageID()[:12]
		}
		fn, _ := tc["function"].(map[string]any)
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		if args == "" {
			args = "{}"
		}
		output = append(output, map[string]any{
			"id":        "fc_" + session.NewMessageID()[:12],
			"type":      "function_call",
			"status":    "completed",
			"call_id":   callID,
			"name":      name,
			"arguments": args,
		})
	}

	var inTok, outTok int
	if u, ok := comp["usage"].(map[string]any); ok {
		if pt, ok := u["prompt_tokens"].(float64); ok {
			inTok = int(pt)
		}
		if ct, ok := u["completion_tokens"].(float64); ok {
			outTok = int(ct)
		}
	}

	return map[string]any{
		"id":          "resp_" + session.NewMessageID()[:16],
		"object":      "response",
		"created_at":  time.Now().Unix(),
		"status":      "completed",
		"model":       modelName,
		"output":      output,
		"output_text": textAcc,
		"usage": map[string]any{
			"input_tokens":  inTok,
			"output_tokens": outTok,
			"total_tokens":  inTok + outTok,
		},
	}
}

type respStreamTool struct {
	itemID      string
	callID      string
	name        string
	arguments   strings.Builder
	outputIndex int
}

type responsesStreamWriter struct {
	origW          http.ResponseWriter
	header         http.Header
	status         int
	started        bool
	isErr          bool
	errBuf         bytes.Buffer
	lineBuf        bytes.Buffer
	requestedModel string
	respID         string
	msgItemID      string
	createdAt      int64
	msgOpened      bool
	textAcc        strings.Builder
	reasoningAcc   strings.Builder
	tools          map[int]*respStreamTool
	toolOrder      []int
	inTok          int
	outTok         int
	finished       bool
}

func (sw *responsesStreamWriter) Header() http.Header { return sw.header }

func (sw *responsesStreamWriter) WriteHeader(code int) {
	if sw.started {
		return
	}
	sw.status = code
	sw.started = true
	if code >= 400 {
		sw.isErr = true
		for k, v := range sw.header {
			sw.origW.Header()[k] = v
		}
		sw.origW.WriteHeader(code)
		return
	}
	sw.origW.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	sw.origW.Header().Set("Cache-Control", "no-cache")
	sw.origW.Header().Set("Connection", "keep-alive")
	sw.origW.WriteHeader(http.StatusOK)
	sw.sendEvent("response.created", map[string]any{
		"response": map[string]any{
			"id":         sw.respID,
			"object":     "response",
			"created_at": sw.createdAt,
			"status":     "in_progress",
			"model":      sw.requestedModel,
			"output":     []any{},
		},
	})
}

func (sw *responsesStreamWriter) Flush() {
	if f, ok := sw.origW.(http.Flusher); ok {
		f.Flush()
	}
}

func (sw *responsesStreamWriter) sendEvent(evType string, data map[string]any) {
	payload := make(map[string]any, len(data)+1)
	for k, v := range data {
		payload[k] = v
	}
	payload["type"] = evType
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(sw.origW, "event: %s\ndata: %s\n\n", evType, string(b))
	sw.Flush()
}

func (sw *responsesStreamWriter) ensureMsgOpened() {
	if sw.msgOpened {
		return
	}
	sw.msgOpened = true
	sw.sendEvent("response.output_item.added", map[string]any{
		"output_index": 0,
		"item": map[string]any{
			"id":      sw.msgItemID,
			"type":    "message",
			"status":  "in_progress",
			"role":    "assistant",
			"content": []any{},
		},
	})
	sw.sendEvent("response.content_part.added", map[string]any{
		"item_id":       sw.msgItemID,
		"output_index":  0,
		"content_index": 0,
		"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

func (sw *responsesStreamWriter) Write(p []byte) (int, error) {
	if !sw.started {
		sw.WriteHeader(http.StatusOK)
	}
	if sw.isErr {
		return sw.origW.Write(p)
	}
	sw.lineBuf.Write(p)
	reader := bufio.NewReader(&sw.lineBuf)
	var remaining bytes.Buffer
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			remaining.WriteString(line)
			break
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			dataStr := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if dataStr == "[DONE]" {
				sw.finish()
				continue
			}
			var chunk map[string]any
			if e := json.Unmarshal([]byte(dataStr), &chunk); e == nil {
				sw.processChunk(chunk)
			}
		}
	}
	sw.lineBuf = remaining
	return len(p), nil
}

func (sw *responsesStreamWriter) processChunk(chunk map[string]any) {
	if sw.finished {
		return
	}
	if u, ok := chunk["usage"].(map[string]any); ok {
		if pt, ok := u["prompt_tokens"].(float64); ok && int(pt) > sw.inTok {
			sw.inTok = int(pt)
		}
		if ct, ok := u["completion_tokens"].(float64); ok && int(ct) > sw.outTok {
			sw.outTok = int(ct)
		}
	}
	choices, _ := chunk["choices"].([]any)
	if len(choices) == 0 {
		return
	}
	c0, _ := choices[0].(map[string]any)
	delta, _ := c0["delta"].(map[string]any)
	if delta == nil {
		return
	}

	if rc, ok := delta["reasoning_content"].(string); ok && rc != "" {
		sw.reasoningAcc.WriteString(rc)
		sw.sendEvent("response.reasoning_summary_text.delta", map[string]any{
			"delta": rc,
		})
	}
	if txt, ok := delta["content"].(string); ok && txt != "" {
		sw.ensureMsgOpened()
		sw.textAcc.WriteString(txt)
		sw.sendEvent("response.output_text.delta", map[string]any{
			"item_id":       sw.msgItemID,
			"output_index":  0,
			"content_index": 0,
			"delta":         txt,
		})
	}
	if tcs, ok := delta["tool_calls"].([]any); ok {
		for _, rawTC := range tcs {
			tc, ok := rawTC.(map[string]any)
			if !ok {
				continue
			}
			idx := 0
			if idxF, ok := tc["index"].(float64); ok {
				idx = int(idxF)
			}
			entry, exists := sw.tools[idx]
			if !exists {
				callID, _ := tc["id"].(string)
				if callID == "" {
					callID = "call_" + session.NewMessageID()[:12]
				}
				fn, _ := tc["function"].(map[string]any)
				name, _ := fn["name"].(string)
				outIdx := idx
				if sw.msgOpened {
					outIdx++
				}
				entry = &respStreamTool{
					itemID:      "fc_" + session.NewMessageID()[:12],
					callID:      callID,
					name:        name,
					outputIndex: outIdx,
				}
				sw.tools[idx] = entry
				sw.toolOrder = append(sw.toolOrder, idx)
				sw.sendEvent("response.output_item.added", map[string]any{
					"output_index": entry.outputIndex,
					"item": map[string]any{
						"id":        entry.itemID,
						"type":      "function_call",
						"status":    "in_progress",
						"call_id":   entry.callID,
						"name":      entry.name,
						"arguments": "",
					},
				})
			}
			if fn, ok := tc["function"].(map[string]any); ok {
				if argPart, ok := fn["arguments"].(string); ok && argPart != "" {
					entry.arguments.WriteString(argPart)
					sw.sendEvent("response.function_call_arguments.delta", map[string]any{
						"item_id":      entry.itemID,
						"output_index": entry.outputIndex,
						"delta":        argPart,
					})
				}
			}
		}
	}
}

func (sw *responsesStreamWriter) finish() {
	if sw.isErr || sw.finished {
		return
	}
	sw.finished = true
	if !sw.started {
		sw.WriteHeader(http.StatusOK)
	}

	output := make([]map[string]any, 0, 2)
	if sw.reasoningAcc.Len() > 0 {
		output = append(output, map[string]any{
			"id":      "rs_" + session.NewMessageID()[:12],
			"type":    "reasoning",
			"summary": []map[string]any{{"type": "summary_text", "text": sw.reasoningAcc.String()}},
		})
	}
	textStr := sw.textAcc.String()
	if sw.msgOpened {
		sw.sendEvent("response.output_text.done", map[string]any{
			"item_id":       sw.msgItemID,
			"output_index":  0,
			"content_index": 0,
			"text":          textStr,
		})
		msgItem := map[string]any{
			"id":     sw.msgItemID,
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": textStr, "annotations": []any{}},
			},
		}
		sw.sendEvent("response.output_item.done", map[string]any{
			"output_index": 0,
			"item":         msgItem,
		})
		output = append(output, msgItem)
	}
	for _, idx := range sw.toolOrder {
		entry := sw.tools[idx]
		args := entry.arguments.String()
		if args == "" {
			args = "{}"
		}
		fcItem := map[string]any{
			"id":        entry.itemID,
			"type":      "function_call",
			"status":    "completed",
			"call_id":   entry.callID,
			"name":      entry.name,
			"arguments": args,
		}
		sw.sendEvent("response.function_call_arguments.done", map[string]any{
			"item_id":      entry.itemID,
			"output_index": entry.outputIndex,
			"arguments":    args,
		})
		sw.sendEvent("response.output_item.done", map[string]any{
			"output_index": entry.outputIndex,
			"item":         fcItem,
		})
		output = append(output, fcItem)
	}

	modelName := sw.requestedModel
	if modelName == "" {
		modelName = "workbuddy"
	}
	sw.sendEvent("response.completed", map[string]any{
		"response": map[string]any{
			"id":          sw.respID,
			"object":      "response",
			"created_at":  sw.createdAt,
			"status":      "completed",
			"model":       modelName,
			"output":      output,
			"output_text": textStr,
			"usage": map[string]any{
				"input_tokens":  sw.inTok,
				"output_tokens": sw.outTok,
				"total_tokens":  sw.inTok + sw.outTok,
			},
		},
	})
}
