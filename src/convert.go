package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type UpstreamResult struct {
	Text             string
	ToolCalls        []ToolCall
	FinishReason     string
	PromptTokens     int
	CompletionTokens int
}

// ===== 上游响应解析 =====

func parseOpenAIResponse(body []byte) (*UpstreamResult, error) {
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	if e, ok := v["error"]; ok {
		return nil, fmt.Errorf("上游错误: %v", e)
	}
	res := &UpstreamResult{FinishReason: "stop"}
	choices, _ := v["choices"].([]any)
	if len(choices) > 0 {
		ch, _ := choices[0].(map[string]any)
		if msg, ok := ch["message"].(map[string]any); ok {
			res.Text = contentToText(msg["content"])
			if tcs, ok := msg["tool_calls"].([]any); ok {
				for _, t := range tcs {
					tm, _ := t.(map[string]any)
					id, _ := tm["id"].(string)
					fn, _ := tm["function"].(map[string]any)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					res.ToolCalls = append(res.ToolCalls, ToolCall{ID: id, Name: name, Arguments: args})
				}
			}
		}
		if fr, ok := ch["finish_reason"].(string); ok {
			res.FinishReason = fr
		}
	}
	if u, ok := v["usage"].(map[string]any); ok {
		if n, ok := num(u["prompt_tokens"]); ok {
			res.PromptTokens = int(n)
		}
		if n, ok := num(u["completion_tokens"]); ok {
			res.CompletionTokens = int(n)
		}
	}
	return res, nil
}

func parseAnthropicResponse(body []byte) (*UpstreamResult, error) {
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, err
	}
	if e, ok := v["error"]; ok {
		return nil, fmt.Errorf("上游错误: %v", e)
	}
	res := &UpstreamResult{FinishReason: "stop"}
	blocks, _ := v["content"].([]any)
	var text strings.Builder
	for _, b := range blocks {
		bm, _ := b.(map[string]any)
		switch t, _ := bm["type"].(string); t {
		case "text":
			s, _ := bm["text"].(string)
			text.WriteString(s)
		case "tool_use":
			id, _ := bm["id"].(string)
			name, _ := bm["name"].(string)
			in, _ := json.Marshal(bm["input"])
			res.ToolCalls = append(res.ToolCalls, ToolCall{ID: id, Name: name, Arguments: string(in)})
		}
	}
	res.Text = text.String()
	if sr, ok := v["stop_reason"].(string); ok {
		res.FinishReason = sr
	}
	if u, ok := v["usage"].(map[string]any); ok {
		if n, ok := num(u["input_tokens"]); ok {
			res.PromptTokens = int(n)
		}
		if n, ok := num(u["output_tokens"]); ok {
			res.CompletionTokens = int(n)
		}
	}
	return res, nil
}

// ===== 入站格式构造（非流式） =====

func openAIStopReason(r string) string {
	switch r {
	case "max_tokens", "length":
		return "length"
	case "tool_use", "tool_calls":
		return "tool_calls"
	case "content_filter":
		return "content_filter"
	}
	return "stop"
}

func anthropicStopReason(r string) string {
	switch r {
	case "length", "max_tokens":
		return "max_tokens"
	case "tool_calls", "tool_use":
		return "tool_use"
	}
	return "end_turn"
}

func renderOpenAIResponse(res *UpstreamResult, model string) []byte {
	msg := map[string]any{"role": "assistant", "content": res.Text}
	if len(res.ToolCalls) > 0 {
		tcs := make([]any, 0, len(res.ToolCalls))
		for _, t := range res.ToolCalls {
			tcs = append(tcs, map[string]any{
				"id": t.ID, "type": "function",
				"function": map[string]any{"name": t.Name, "arguments": t.Arguments},
			})
		}
		msg["tool_calls"] = tcs
	}
	out := map[string]any{
		"id":      "chatcmpl-" + randomID(12),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index": 0, "message": msg, "finish_reason": openAIStopReason(res.FinishReason),
		}},
		"usage": map[string]any{
			"prompt_tokens": res.PromptTokens, "completion_tokens": res.CompletionTokens,
			"total_tokens": res.PromptTokens + res.CompletionTokens,
		},
	}
	b, _ := json.Marshal(out)
	return b
}

func renderAnthropicResponse(res *UpstreamResult, model string) []byte {
	content := make([]any, 0, len(res.ToolCalls)+1)
	if res.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": res.Text})
	}
	for _, t := range res.ToolCalls {
		var in any = map[string]any{}
		_ = json.Unmarshal([]byte(t.Arguments), &in)
		content = append(content, map[string]any{"type": "tool_use", "id": t.ID, "name": t.Name, "input": in})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{"type": "text", "text": ""})
	}
	out := map[string]any{
		"id":          "msg_" + randomID(12),
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     content,
		"stop_reason": anthropicStopReason(res.FinishReason),
		"usage": map[string]any{
			"input_tokens": res.PromptTokens, "output_tokens": res.CompletionTokens,
		},
	}
	b, _ := json.Marshal(out)
	return b
}

// renderError 按入站协议输出错误体。
func renderError(ingress string, code int, msg string) []byte {
	if ingress == "anthropic" {
		b, _ := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{"type": "api_error", "message": msg},
		})
		return b
	}
	b, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": msg, "type": "upstream_error"},
	})
	return b
}

func randomID(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	seed := time.Now().UnixNano()
	for i := range out {
		seed = seed*6364136223846793005 + 1442695040888963407
		out[i] = chars[uint64(seed)>>33%uint64(len(chars))]
	}
	return string(out)
}