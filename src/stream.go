package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ===== 流式输出 sink =====

type sink interface {
	Start()
	Text(string)
	Tool(ToolCall)
	Close(reason string, promptTokens, completionTokens int)
	Fail(msg string)
}

func jsonBytes(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ----- OpenAI 入站 -----

type openAISink struct {
	w       http.ResponseWriter
	fl      http.Flusher
	id      string
	model   string
	started bool
	finish  bool
}

func newOpenAISink(w http.ResponseWriter, model string) *openAISink {
	fl, _ := w.(http.Flusher)
	return &openAISink{w: w, fl: fl, id: "chatcmpl-" + randomID(12), model: model}
}

func (s *openAISink) emit(v any) {
	fmt.Fprintf(s.w, "data: %s\n\n", jsonBytes(v))
	if s.fl != nil {
		s.fl.Flush()
	}
}

func (s *openAISink) Start() {}

func (s *openAISink) chunk(delta map[string]any, finish any) {
	s.emit(map[string]any{
		"id": s.id, "object": "chat.completion.chunk", "created": nowUnix(),
		"model": s.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	})
}

func (s *openAISink) Text(t string) {
	if t == "" {
		return
	}
	s.chunk(map[string]any{"content": t}, nil)
}

func (s *openAISink) Tool(t ToolCall) {
	s.chunk(map[string]any{
		"tool_calls": []any{map[string]any{
			"index": 0, "id": t.ID, "type": "function",
			"function": map[string]any{"name": t.Name, "arguments": t.Arguments},
		}},
	}, nil)
}

func (s *openAISink) Close(reason string, pt, ct int) {
	if s.finish {
		return
	}
	s.finish = true
	s.chunk(map[string]any{}, openAIStopReason(reason))
	if pt > 0 || ct > 0 {
		s.emit(map[string]any{
			"id": s.id, "object": "chat.completion.chunk", "created": nowUnix(), "model": s.model,
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct},
		})
	}
	fmt.Fprint(s.w, "data: [DONE]\n\n")
	if s.fl != nil {
		s.fl.Flush()
	}
}

func (s *openAISink) Fail(msg string) {
	s.emit(map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}})
	fmt.Fprint(s.w, "data: [DONE]\n\n")
	if s.fl != nil {
		s.fl.Flush()
	}
}

// ----- Anthropic 入站 -----

type anthropicSink struct {
	w          http.ResponseWriter
	fl         http.Flusher
	id         string
	model      string
	msgStarted bool
	textOpen   bool
	blockIndex int
	closed     bool
}

func newAnthropicSink(w http.ResponseWriter, model string) *anthropicSink {
	fl, _ := w.(http.Flusher)
	return &anthropicSink{w: w, fl: fl, id: "msg_" + randomID(12), model: model}
}

func (s *anthropicSink) event(name string, v any) {
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, jsonBytes(v))
	if s.fl != nil {
		s.fl.Flush()
	}
}

func (s *anthropicSink) Start() {
	if s.msgStarted {
		return
	}
	s.msgStarted = true
	s.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": s.id, "type": "message", "role": "assistant",
			"model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (s *anthropicSink) openText() {
	if s.textOpen {
		return
	}
	s.textOpen = true
	s.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": s.blockIndex,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
}

func (s *anthropicSink) Text(t string) {
	if t == "" {
		return
	}
	s.Start()
	s.openText()
	s.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": s.blockIndex,
		"delta": map[string]any{"type": "text_delta", "text": t},
	})
}

func (s *anthropicSink) Tool(t ToolCall) {
	s.Start()
	if s.textOpen {
		s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIndex})
		s.textOpen = false
		s.blockIndex++
	}
	idx := s.blockIndex
	s.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": idx,
		"content_block": map[string]any{"type": "tool_use", "id": t.ID, "name": t.Name, "input": map[string]any{}},
	})
	if t.Arguments != "" {
		s.event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": idx,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": t.Arguments},
		})
	}
	s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	s.blockIndex++
}

func (s *anthropicSink) Close(reason string, pt, ct int) {
	if s.closed {
		return
	}
	s.closed = true
	s.Start()
	if s.textOpen {
		s.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIndex})
		s.textOpen = false
	}
	s.event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStopReason(reason), "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": ct},
	})
	s.event("message_stop", map[string]any{"type": "message_stop"})
}

func (s *anthropicSink) Fail(msg string) {
	s.event("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "api_error", "message": msg},
	})
}

// ===== 上游 SSE 解析 =====

type sseEvent struct {
	Name string
	Data string
}

func readSSE(r io.Reader, fn func(sseEvent) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var name string
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if data.Len() > 0 {
				if err := fn(sseEvent{Name: name, Data: data.String()}); err != nil {
					return err
				}
			}
			name = ""
			data.Reset()
			continue
		}
		if strings.HasPrefix(line, "event:") {
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			d := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data.Len() > 0 {
				data.WriteString("\n")
			}
			data.WriteString(d)
		}
	}
	if data.Len() > 0 {
		if err := fn(sseEvent{Name: name, Data: data.String()}); err != nil {
			return err
		}
	}
	return sc.Err()
}

// toolAccum 累积流式工具调用参数
type toolAccum struct {
	order []string
	byKey map[string]*ToolCall
}

func newToolAccum() *toolAccum {
	return &toolAccum{byKey: map[string]*ToolCall{}}
}

func (a *toolAccum) add(key, id, name, argsFragment string) {
	t, ok := a.byKey[key]
	if !ok {
		t = &ToolCall{ID: id, Name: name}
		a.byKey[key] = t
		a.order = append(a.order, key)
	}
	if t.ID == "" {
		t.ID = id
	}
	if t.Name == "" {
		t.Name = name
	}
	t.Arguments += argsFragment
}

func (a *toolAccum) all() []ToolCall {
	out := make([]ToolCall, 0, len(a.order))
	for _, k := range a.order {
		out = append(out, *a.byKey[k])
	}
	return out
}

// streamResult 记录一次流式转发的统计
type streamResult struct {
	PromptTokens     int
	CompletionTokens int
	FinishReason     string
	Text             string
	ToolCalls        []ToolCall
}

// pumpStream 把上游 SSE 转成入站协议。
func pumpStream(upstreamKind string, resp *http.Response, out sink, model string) (*streamResult, error) {
	res := &streamResult{FinishReason: "stop"}
	tools := newToolAccum()
	var text strings.Builder
	defer resp.Body.Close()

	err := readSSE(resp.Body, func(ev sseEvent) error {
		if ev.Data == "[DONE]" {
			return errStop
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(ev.Data), &m); err != nil {
			return nil
		}
		switch upstreamKind {
		case "openai":
			if u, ok := m["usage"].(map[string]any); ok {
				if n, ok := num(u["prompt_tokens"]); ok {
					res.PromptTokens = int(n)
				}
				if n, ok := num(u["completion_tokens"]); ok {
					res.CompletionTokens = int(n)
				}
			}
			if e, ok := m["error"]; ok {
				out.Fail(fmt.Sprint(e))
				return errStop
			}
			choices, _ := m["choices"].([]any)
			if len(choices) == 0 {
				return nil
			}
			ch, _ := choices[0].(map[string]any)
			if fr, ok := ch["finish_reason"].(string); ok && fr != "" {
				res.FinishReason = fr
			}
			delta, _ := ch["delta"].(map[string]any)
			if delta == nil {
				return nil
			}
			if s, ok := delta["content"].(string); ok && s != "" {
				text.WriteString(s)
				out.Text(s)
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for i, t := range tcs {
					tm, _ := t.(map[string]any)
					fn, _ := tm["function"].(map[string]any)
					key := fmt.Sprint(i)
					if idx, ok := num(tm["index"]); ok {
						key = fmt.Sprint(int(idx))
					}
					id, _ := tm["id"].(string)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					tools.add(key, id, name, args)
				}
			}
		case "anthropic":
			if u, ok := m["usage"].(map[string]any); ok {
				if n, ok := num(u["input_tokens"]); ok && n > 0 {
					res.PromptTokens = int(n)
				}
				if n, ok := num(u["output_tokens"]); ok && n > 0 {
					res.CompletionTokens = int(n)
				}
			}
			if t, _ := m["type"].(string); t == "error" {
				out.Fail(fmt.Sprint(m["error"]))
				return errStop
			}
			if t, _ := m["delta"].(map[string]any); t != nil {
				if dt, _ := t["type"].(string); dt == "text_delta" {
					if s, ok := t["text"].(string); ok && s != "" {
						text.WriteString(s)
						out.Text(s)
					}
				}
				if sr, ok := t["stop_reason"].(string); ok && sr != "" {
					res.FinishReason = sr
				}
			}
			if t, _ := m["content_block"].(map[string]any); t != nil {
				if bt, _ := t["type"].(string); bt == "tool_use" {
					idx := "0"
					if n, ok := num(m["index"]); ok {
						idx = fmt.Sprint(int(n))
					}
					id, _ := t["id"].(string)
					name, _ := t["name"].(string)
					tools.add(idx, id, name, "")
				}
			}
			if t, _ := m["delta"].(map[string]any); t != nil {
				if dt, _ := t["type"].(string); dt == "input_json_delta" {
					idx := "0"
					if n, ok := num(m["index"]); ok {
						idx = fmt.Sprint(int(n))
					}
					if s, ok := t["partial_json"].(string); ok {
						tools.add(idx, "", "", s)
					}
				}
			}
			if t, _ := m["message"].(map[string]any); t != nil {
				if u, ok := t["usage"].(map[string]any); ok {
					if n, ok := num(u["input_tokens"]); ok && n > 0 {
						res.PromptTokens = int(n)
					}
				}
			}
		}
		return nil
	})
	res.Text = text.String()
	res.ToolCalls = tools.all()
	for _, tc := range res.ToolCalls {
		out.Tool(tc)
	}
	if err == errStop || err == nil {
		return res, nil
	}
	return res, err
}

var errStop = fmt.Errorf("stream-stop")