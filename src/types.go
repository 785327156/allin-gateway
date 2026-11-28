package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ===== 内部统一表示 =====

type ContentPart struct {
	Type      string `json:"type"` // text | image
	Text      string `json:"text,omitempty"`
	ImageURL  string `json:"imageURL,omitempty"`
	ImageB64  string `json:"imageB64,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON 字符串
}

type Message struct {
	Role       string        `json:"role"` // system|user|assistant|tool
	Content    []ContentPart `json:"content"`
	ToolCalls  []ToolCall    `json:"toolCalls,omitempty"`
	ToolCallID string        `json:"toolCallId,omitempty"`
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

type UnionReq struct {
	Model       string
	Stream      bool
	System      string
	Messages    []Message
	MaxTokens   int
	Temperature *float64
	TopP        *float64
	Stop        []string
	Tools       []ToolDef
	ToolChoice  any
	Ingress     string // openai | anthropic
	Raw         map[string]any
}

func (r *UnionReq) PromptText() string {
	var b strings.Builder
	if r.System != "" {
		b.WriteString(r.System)
		b.WriteString("\n")
	}
	for _, m := range r.Messages {
		for _, c := range m.Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
				b.WriteString("\n")
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// ===== OpenAI 入站解析 =====

func parseOpenAIRequest(raw map[string]any) (*UnionReq, error) {
	req := &UnionReq{Ingress: "openai", Raw: raw}
	req.Model, _ = raw["model"].(string)
	if req.Model == "" {
		return nil, fmt.Errorf("缺少 model 字段")
	}
	if b, ok := raw["stream"].(bool); ok {
		req.Stream = b
	}
	if n, ok := num(raw["max_tokens"]); ok {
		req.MaxTokens = int(n)
	} else if n, ok := num(raw["max_completion_tokens"]); ok {
		req.MaxTokens = int(n)
	}
	req.Temperature = numPtr(raw["temperature"])
	req.TopP = numPtr(raw["top_p"])
	req.Stop = parseStop(raw["stop"])
	req.ToolChoice = raw["tool_choice"]

	if arr, ok := raw["tools"].([]any); ok {
		for _, t := range arr {
			tm, _ := t.(map[string]any)
			fn, _ := tm["function"].(map[string]any)
			if fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			desc, _ := fn["description"].(string)
			var schema json.RawMessage
			if p, ok := fn["parameters"]; ok {
				b, _ := json.Marshal(p)
				schema = b
			} else {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			req.Tools = append(req.Tools, ToolDef{Name: name, Description: desc, Schema: schema})
		}
	}

	msgs, _ := raw["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		role, _ := mm["role"].(string)
		switch role {
		case "system", "developer":
			req.System = strings.TrimSpace(req.System + "\n" + contentToText(mm["content"]))
		case "user":
			req.Messages = append(req.Messages, Message{Role: "user", Content: parseOpenAIContent(mm["content"])})
		case "assistant":
			msg := Message{Role: "assistant", Content: parseOpenAIContent(mm["content"])}
			if tcs, ok := mm["tool_calls"].([]any); ok {
				for _, t := range tcs {
					tm, _ := t.(map[string]any)
					id, _ := tm["id"].(string)
					fn, _ := tm["function"].(map[string]any)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: id, Name: name, Arguments: args})
				}
			}
			req.Messages = append(req.Messages, msg)
		case "tool":
			id, _ := mm["tool_call_id"].(string)
			req.Messages = append(req.Messages, Message{
				Role: "tool", ToolCallID: id,
				Content: []ContentPart{{Type: "text", Text: contentToText(mm["content"])}},
			})
		}
	}
	return req, nil
}

func parseOpenAIContent(v any) []ContentPart {
	switch c := v.(type) {
	case string:
		if c == "" {
			return nil
		}
		return []ContentPart{{Type: "text", Text: c}}
	case []any:
		var out []ContentPart
		for _, p := range c {
			pm, _ := p.(map[string]any)
			t, _ := pm["type"].(string)
			switch t {
			case "text", "input_text":
				s, _ := pm["text"].(string)
				out = append(out, ContentPart{Type: "text", Text: s})
			case "image_url", "input_image":
				switch iu := pm["image_url"].(type) {
				case string:
					out = append(out, ContentPart{Type: "image", ImageURL: iu})
				case map[string]any:
					u, _ := iu["url"].(string)
					if strings.HasPrefix(u, "data:") {
						out = append(out, ContentPart{Type: "image", ImageURL: u})
					} else {
						out = append(out, ContentPart{Type: "image", ImageURL: u})
					}
				}
			}
		}
		return out
	}
	return nil
}

func contentToText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, p := range c {
			pm, _ := p.(map[string]any)
			if s, ok := pm["text"].(string); ok {
				sb.WriteString(s)
			}
		}
		return sb.String()
	}
	return ""
}

// ===== Anthropic 入站解析 =====

func parseAnthropicRequest(raw map[string]any) (*UnionReq, error) {
	req := &UnionReq{Ingress: "anthropic", Raw: raw}
	req.Model, _ = raw["model"].(string)
	if req.Model == "" {
		return nil, fmt.Errorf("缺少 model 字段")
	}
	if b, ok := raw["stream"].(bool); ok {
		req.Stream = b
	}
	if n, ok := num(raw["max_tokens"]); ok {
		req.MaxTokens = int(n)
	}
	req.Temperature = numPtr(raw["temperature"])
	req.TopP = numPtr(raw["top_p"])
	if s, ok := raw["stop_sequences"].([]any); ok {
		for _, v := range s {
			if str, ok := v.(string); ok {
				req.Stop = append(req.Stop, str)
			}
		}
	}
	req.ToolChoice = raw["tool_choice"]
	if sys := raw["system"]; sys != nil {
		req.System = strings.TrimSpace(contentToText(sys))
	}

	if arr, ok := raw["tools"].([]any); ok {
		for _, t := range arr {
			tm, _ := t.(map[string]any)
			name, _ := tm["name"].(string)
			desc, _ := tm["description"].(string)
			var schema json.RawMessage
			if p, ok := tm["input_schema"]; ok {
				b, _ := json.Marshal(p)
				schema = b
			} else {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			req.Tools = append(req.Tools, ToolDef{Name: name, Description: desc, Schema: schema})
		}
	}

	msgs, _ := raw["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		role, _ := mm["role"].(string)
		msg := Message{Role: role}
		switch c := mm["content"].(type) {
		case string:
			msg.Content = []ContentPart{{Type: "text", Text: c}}
		case []any:
			for _, p := range c {
				pm, _ := p.(map[string]any)
				t, _ := pm["type"].(string)
				switch t {
				case "text":
					s, _ := pm["text"].(string)
					msg.Content = append(msg.Content, ContentPart{Type: "text", Text: s})
				case "image":
					src, _ := pm["source"].(map[string]any)
					st, _ := src["type"].(string)
					if st == "base64" {
						data, _ := src["data"].(string)
						mt, _ := src["media_type"].(string)
						msg.Content = append(msg.Content, ContentPart{Type: "image", ImageB64: data, MediaType: mt})
					} else if st == "url" {
						u, _ := src["url"].(string)
						msg.Content = append(msg.Content, ContentPart{Type: "image", ImageURL: u})
					}
				case "tool_use":
					id, _ := pm["id"].(string)
					name, _ := pm["name"].(string)
					in, _ := json.Marshal(pm["input"])
					msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: id, Name: name, Arguments: string(in)})
				case "tool_result":
					id, _ := pm["tool_use_id"].(string)
					out := Message{Role: "tool", ToolCallID: id,
						Content: []ContentPart{{Type: "text", Text: contentToText(pm["content"])}}}
					req.Messages = append(req.Messages, out)
				}
			}
		}
		if len(msg.Content) > 0 || len(msg.ToolCalls) > 0 {
			req.Messages = append(req.Messages, msg)
		}
	}
	return req, nil
}

// ===== 出站构造：OpenAI =====

func buildOpenAIBody(req *UnionReq, upstreamModel string, stream bool) map[string]any {
	body := map[string]any{"model": upstreamModel}
	msgs := make([]any, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			msgs = append(msgs, map[string]any{
				"role": "tool", "tool_call_id": m.ToolCallID,
				"content": partsText(m.Content),
			})
		default:
			o := map[string]any{"role": m.Role, "content": partsToOpenAI(m.Content)}
			if len(m.ToolCalls) > 0 {
				tcs := make([]any, 0, len(m.ToolCalls))
				for _, t := range m.ToolCalls {
					tcs = append(tcs, map[string]any{
						"id": t.ID, "type": "function",
						"function": map[string]any{"name": t.Name, "arguments": t.Arguments},
					})
				}
				o["tool_calls"] = tcs
			}
			msgs = append(msgs, o)
		}
	}
	body["messages"] = msgs
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		body["stop"] = req.Stop
	}
	if len(req.Tools) > 0 {
		ts := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			ts = append(ts, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": t.Name, "description": t.Description,
					"parameters": json.RawMessage(t.Schema),
				},
			})
		}
		body["tools"] = ts
		if req.ToolChoice != nil {
			body["tool_choice"] = openAIToolChoice(req.ToolChoice)
		}
	}
	if stream {
		body["stream"] = true
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	return body
}

func openAIToolChoice(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if t, _ := m["type"].(string); t == "auto" || t == "any" || t == "none" {
		if t == "any" {
			return "required"
		}
		return t
	}
	if name, ok := m["name"].(string); ok {
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}
	}
	return v
}

func partsToOpenAI(parts []ContentPart) any {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 && parts[0].Type == "text" {
		return parts[0].Text
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			out = append(out, map[string]any{"type": "text", "text": p.Text})
		case "image":
			url := p.ImageURL
			if url == "" && p.ImageB64 != "" {
				mt := p.MediaType
				if mt == "" {
					mt = "image/png"
				}
				url = "data:" + mt + ";base64," + p.ImageB64
			}
			out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}})
		}
	}
	return out
}

func partsText(parts []ContentPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

// ===== 出站构造：Anthropic =====

func buildAnthropicBody(req *UnionReq, upstreamModel string, stream bool) map[string]any {
	body := map[string]any{"model": upstreamModel}
	if req.MaxTokens > 0 {
		body["max_tokens"] = req.MaxTokens
	} else {
		body["max_tokens"] = 4096
	}
	if req.System != "" {
		body["system"] = req.System
	}
	msgs := make([]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		switch m.Role {
		case "tool":
			msgs = append(msgs, map[string]any{
				"role": "user",
				"content": []any{map[string]any{
					"type": "tool_result", "tool_use_id": m.ToolCallID,
					"content": partsText(m.Content),
				}},
			})
		default:
			content := make([]any, 0, len(m.Content)+len(m.ToolCalls))
			for _, p := range m.Content {
				switch p.Type {
				case "text":
					if p.Text != "" {
						content = append(content, map[string]any{"type": "text", "text": p.Text})
					}
				case "image":
					if p.ImageB64 != "" {
						mt := p.MediaType
						if mt == "" {
							mt = "image/png"
						}
						content = append(content, map[string]any{"type": "image", "source": map[string]any{
							"type": "base64", "media_type": mt, "data": p.ImageB64}})
					}
				}
			}
			for _, t := range m.ToolCalls {
				var in any = map[string]any{}
				_ = json.Unmarshal([]byte(t.Arguments), &in)
				content = append(content, map[string]any{"type": "tool_use", "id": t.ID, "name": t.Name, "input": in})
			}
			if len(content) == 0 {
				content = append(content, map[string]any{"type": "text", "text": ""})
			}
			msgs = append(msgs, map[string]any{"role": m.Role, "content": content})
		}
	}
	body["messages"] = msgs
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if len(req.Stop) > 0 {
		body["stop_sequences"] = req.Stop
	}
	if len(req.Tools) > 0 {
		ts := make([]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			ts = append(ts, map[string]any{
				"name": t.Name, "description": t.Description,
				"input_schema": json.RawMessage(t.Schema),
			})
		}
		body["tools"] = ts
		if req.ToolChoice != nil {
			if m, ok := req.ToolChoice.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "any" {
					body["tool_choice"] = map[string]any{"type": "any"}
				} else if name, ok := m["name"].(string); ok {
					body["tool_choice"] = map[string]any{"type": "tool", "name": name}
				}
			}
		}
	}
	if stream {
		body["stream"] = true
	}
	return body
}

// ===== 工具函数 =====

func num(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func numPtr(v any) *float64 {
	if n, ok := num(v); ok {
		return &n
	}
	return nil
}

func parseStop(v any) []string {
	switch s := v.(type) {
	case string:
		return []string{s}
	case []any:
		var out []string
		for _, x := range s {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}
