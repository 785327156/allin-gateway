package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/template"
	"time"
)

// ===== JSONPath（点号 + 数字索引） =====

func jsonPath(v any, path string) any {
	if path == "" {
		return nil
	}
	cur := v
	for _, seg := range strings.Split(path, ".") {
		if seg == "" {
			continue
		}
		switch node := cur.(type) {
		case map[string]any:
			cur = node[seg]
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			cur = node[i]
		default:
			return nil
		}
	}
	return cur
}

func jsonPathString(v any, path string) string {
	got := jsonPath(v, path)
	if got == nil {
		return ""
	}
	switch t := got.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func jsonPathInt(v any, path string) int {
	if path == "" {
		return 0
	}
	if n, ok := num(jsonPath(v, path)); ok {
		return int(n)
	}
	return 0
}

// ===== 模板渲染 =====

func renderTemplate(tpl string, req *UnionReq, upstreamModel string, stream bool) (string, error) {
	if strings.TrimSpace(tpl) == "" {
		return "", nil
	}
	t, err := template.New("body").Option("missingkey=zero").Parse(tpl)
	if err != nil {
		return "", err
	}
	msgs := make([]map[string]any, 0, len(req.Messages))
	for _, m := range req.Messages {
		msgs = append(msgs, map[string]any{"role": m.Role, "content": partsText(m.Content)})
	}
	msgsJSON, _ := json.Marshal(msgs)
	data := map[string]any{
		"Model":       upstreamModel,
		"Prompt":      req.PromptText(),
		"System":      req.System,
		"Messages":    string(msgsJSON),
		"Stream":      stream,
		"MaxTokens":   req.MaxTokens,
		"Temperature": derefF(req.Temperature),
		"TopP":        derefF(req.TopP),
	}
	var sb strings.Builder
	if err := t.Execute(&sb, data); err != nil {
		return "", err
	}
	return sb.String(), nil
}

func derefF(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

// ===== 自定义上游请求 =====

func (g *Gateway) attemptTemplate(w http.ResponseWriter, r *http.Request, req *UnionReq, t target, start time.Time) (bool, bool, string) {
	p := t.Provider
	tpl := p.Template
	targetURL := strings.TrimSpace(tpl.URL)
	if targetURL == "" {
		targetURL = p.BaseURL
	}
	method := strings.ToUpper(strings.TrimSpace(tpl.Method))
	if method == "" {
		method = http.MethodPost
	}
	bodyStr, err := renderTemplate(tpl.Body, req, t.Model, req.Stream)
	if err != nil {
		return false, false, "模板渲染失败: " + err.Error()
	}
	var bodyReader io.Reader
	if bodyStr != "" {
		bodyReader = strings.NewReader(bodyStr)
	}
	httpReq, err := http.NewRequestWithContext(r.Context(), method, targetURL, bodyReader)
	if err != nil {
		return false, false, err.Error()
	}
	for k, v := range tpl.Headers {
		httpReq.Header.Set(k, v)
	}
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	g.applyHeaders(httpReq, t)
	if httpReq.Header.Get("Content-Type") == "" && bodyStr != "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.stream.Do(httpReq)
	if err != nil {
		g.markCool(p, t.Account)
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: "template", Status: 0, Err: err.Error(), Switched: true, Kind: "custom"})
		return false, true, "连接失败: " + err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		retry := resp.StatusCode == 429 || resp.StatusCode >= 500
		if retry {
			g.markCool(p, t.Account)
		}
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: "template", Status: resp.StatusCode, Err: truncate(string(errBody), 200), Switched: retry, Kind: "custom"})
		if !retry {
			w.WriteHeader(resp.StatusCode)
			w.Write(errBody)
			return true, false, ""
		}
		return false, true, fmt.Sprintf("上游 %d", resp.StatusCode)
	}

	if req.Stream {
		var out sink
		if req.Ingress == "anthropic" {
			out = newAnthropicSink(w, req.Model)
		} else {
			out = newOpenAISink(w, req.Model)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		out.Start()
		txt, pt, ct := pumpTemplateStream(resp, tpl, req, out)
		out.Close("stop", pt, ct)
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: "template", Status: 200, PromptTokens: pt, CompletionTokens: ct, Stream: true, Kind: "custom"})
		_ = txt
		return true, false, ""
	}

	raw, _ := io.ReadAll(resp.Body)
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		// 非 JSON 响应：当作纯文本
		parsed = map[string]any{"text": string(raw)}
	}
	text := jsonPathString(parsed, tpl.ResponsePath)
	if text == "" {
		text = jsonPathString(parsed, "text")
	}
	if text == "" {
		text = string(raw)
	}
	res := &UpstreamResult{
		Text: text, FinishReason: "stop",
		PromptTokens:     jsonPathInt(parsed, tpl.PromptTokensPath),
		CompletionTokens: jsonPathInt(parsed, tpl.CompletionTokensPath),
	}
	var outBytes []byte
	if req.Ingress == "anthropic" {
		outBytes = renderAnthropicResponse(res, req.Model)
	} else {
		outBytes = renderOpenAIResponse(res, req.Model)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	w.Write(outBytes)
	g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
		Path: "template", Status: 200, PromptTokens: res.PromptTokens, CompletionTokens: res.CompletionTokens, Kind: "custom"})
	return true, false, ""
}

func pumpTemplateStream(resp *http.Response, tpl *ReqTemplate, req *UnionReq, out sink) (string, int, int) {
	ct := resp.Header.Get("Content-Type")
	var sb strings.Builder
	pt, comp := 0, 0
	if !strings.Contains(ct, "event-stream") {
		raw, _ := io.ReadAll(resp.Body)
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			txt := jsonPathString(parsed, tpl.ResponsePath)
			if txt == "" {
				txt = string(raw)
			}
			out.Text(txt)
			sb.WriteString(txt)
			pt = jsonPathInt(parsed, tpl.PromptTokensPath)
			comp = jsonPathInt(parsed, tpl.CompletionTokensPath)
		}
		return sb.String(), pt, comp
	}
	readSSE(resp.Body, func(ev sseEvent) error {
		if ev.Data == "[DONE]" {
			return errStop
		}
		var parsed any
		if json.Unmarshal([]byte(ev.Data), &parsed) != nil {
			return nil
		}
		txt := jsonPathString(parsed, tpl.StreamPath)
		if txt == "" {
			txt = jsonPathString(parsed, tpl.ResponsePath)
		}
		if txt != "" {
			sb.WriteString(txt)
			out.Text(txt)
		}
		if n := jsonPathInt(parsed, tpl.PromptTokensPath); n > 0 {
			pt = n
		}
		if n := jsonPathInt(parsed, tpl.CompletionTokensPath); n > 0 {
			comp = n
		}
		return nil
	})
	return sb.String(), pt, comp
}

// ===== cURL 解析 =====

type CurlParse struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Host    string            `json:"host"`
	Model   string            `json:"model"`
}

// ParseCurl 解析浏览器复制出来的 cURL 命令。
func ParseCurl(input string) (*CurlParse, error) {
	s := strings.ReplaceAll(input, "\\\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	fields, err := splitCurl(s)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 || fields[0] != "curl" {
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "curl") {
			return nil, fmt.Errorf("不是 curl 命令")
		}
	}
	out := &CurlParse{Method: "GET", Headers: map[string]string{}}
	for i := 1; i < len(fields); i++ {
		f := fields[i]
		next := func() string {
			if i+1 < len(fields) {
				i++
				return fields[i]
			}
			return ""
		}
		switch {
		case f == "-X" || f == "--request":
			out.Method = strings.ToUpper(next())
		case f == "-H" || f == "--header":
			kv := next()
			if k, v, ok := strings.Cut(kv, ":"); ok {
				name := strings.TrimSpace(k)
				val := strings.TrimSpace(v)
				out.Headers[name] = val
				if strings.EqualFold(name, "cookie") {
					out.Headers[name] = val
				}
			}
		case f == "--data" || f == "--data-raw" || f == "--data-binary" || f == "-d":
			out.Body = next()
			if out.Method == "GET" {
				out.Method = "POST"
			}
		case f == "--compressed" || f == "-s" || f == "-S" || f == "--insecure" || f == "-k" || f == "-L":
			// 忽略
		case strings.HasPrefix(f, "http://") || strings.HasPrefix(f, "https://"):
			out.URL = f
		case strings.HasPrefix(f, "'") && out.URL == "":
			out.URL = strings.Trim(f, "'")
		}
	}
	if out.URL == "" {
		return nil, fmt.Errorf("没有从 cURL 中解析到 URL")
	}
	u, err := url.Parse(out.URL)
	if err != nil {
		return nil, fmt.Errorf("URL 不合法: %v", err)
	}
	out.Host = u.Scheme + "://" + u.Host
	if m, ok := out.Headers["content-type"]; ok {
		out.Headers["content-type"] = m
	}
	if out.Body != "" {
		var b map[string]any
		if json.Unmarshal([]byte(out.Body), &b) == nil {
			if ms, ok := b["model"].(string); ok {
				out.Model = ms
			}
		}
	}
	return out, nil
}

// splitCurl 按 shell 规则切分，支持单双引号。
func splitCurl(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inSingle, inDouble, escaped := false, false, false
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			cur.WriteByte(c)
			escaped = false
		case c == '\\' && !inSingle:
			escaped = true
		case c == '\'' && !inDouble:
			inSingle = !inSingle
		case c == '"' && !inSingle:
			inDouble = !inDouble
		case (c == ' ' || c == '\t' || c == '\n') && !inSingle && !inDouble:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	flush()
	return out, nil
}

// BuildTemplateFromCurl 把 cURL 解析结果转成供应商模板。
func BuildTemplateFromCurl(c *CurlParse) *ReqTemplate {
	body := c.Body
	if body != "" {
		body = strings.ReplaceAll(body, "\"model\":\""+c.Model+"\"", "\"model\":\"{{.Model}}\"")
		body = strings.ReplaceAll(body, "\"model\": \""+c.Model+"\"", "\"model\": \"{{.Model}}\"")
	}
	tpl := &ReqTemplate{
		URL: c.URL, Method: c.Method, Headers: map[string]string{}, Body: body,
		ResponsePath: "choices.0.message.content", StreamPath: "choices.0.delta.content",
		PromptTokensPath: "usage.prompt_tokens", CompletionTokensPath: "usage.completion_tokens",
	}
	for k, v := range c.Headers {
		if strings.EqualFold(k, "cookie") || strings.EqualFold(k, "authorization") {
			continue
		}
		tpl.Headers[k] = v
	}
	return tpl
}

func nowUnix() int64 { return time.Now().Unix() }

var _ = bytes.NewReader
