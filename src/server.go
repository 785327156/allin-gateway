package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Gateway struct {
	store   *Store
	ledger  *Ledger
	client  *http.Client
	stream  *http.Client
	sem     chan struct{}
	rlMu    sync.Mutex
	rlCount int
	rlStart time.Time

	rrMu  sync.Mutex
	rrIdx map[string]int

	cooldownMu sync.Mutex
	cooldown   map[string]time.Time

	ctl       *Control
	startedAt time.Time
	reqTotal  atomic.Int64
	reqOK     atomic.Int64
	reqFail   atomic.Int64
}

func NewGateway(st *Store) *Gateway {
	cfg := st.Get()
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   time.Duration(cfg.Server.ConnectTimeoutSec) * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        128,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &Gateway{
		store:    st,
		ledger:   NewLedger(st.LedgerPath()),
		client:   &http.Client{Transport: transport, Timeout: time.Duration(cfg.Server.RequestTimeoutSec) * time.Second},
		stream:   &http.Client{Transport: transport},
		sem:      make(chan struct{}, cfg.Server.MaxConcurrent),
		rrIdx:    map[string]int{},
		cooldown: map[string]time.Time{},
		startedAt: time.Now(),
	}
}

// ===== 路由解析 =====

type target struct {
	Provider *Provider
	Account  *Account
	Model    string
	Public   string
	GroupID  string
}

func (g *Gateway) resolveTargets(model string) ([]target, error) {
	cfg := g.store.Get()
	var out []target

	addProd := func(p *Provider, m, pub, groupID string) {
		if !p.Enabled {
			return
		}
		acc := g.pickAccount(p)
		out = append(out, target{Provider: p, Account: acc, Model: m, Public: pub, GroupID: groupID})
	}

	if strings.HasPrefix(model, "group/") {
		gid := strings.TrimPrefix(model, "group/")
		grp := cfg.GroupByID(gid)
		if grp == nil || !grp.Enabled {
			return nil, fmt.Errorf("路由组不存在或未启用: %s", gid)
		}
		targets := make([]target, 0, len(grp.Members))
		for _, m := range grp.Members {
			p := cfg.ProviderByID(m.Provider)
			if p == nil || !p.Enabled {
				continue
			}
			acc := g.pickAccount(p)
			targets = append(targets, target{Provider: p, Account: acc, Model: m.Model, Public: model, GroupID: gid})
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("路由组没有可用成员: %s", gid)
		}
		switch grp.Mode {
		case "roundrobin":
			g.rrMu.Lock()
			start := g.rrIdx[gid] % len(targets)
			g.rrIdx[gid]++
			g.rrMu.Unlock()
			targets = append(targets[start:], targets[:start]...)
		case "least":
			sort.SliceStable(targets, func(i, j int) bool {
				return g.loadOf(targets[i]) < g.loadOf(targets[j])
			})
		}
		return targets, nil
	}

	if i := strings.Index(model, "/"); i > 0 {
		if p := cfg.ProviderByID(model[:i]); p != nil {
			addProd(p, model[i+1:], model, "")
			if len(out) == 0 {
				return nil, fmt.Errorf("供应商 %s 未启用", model[:i])
			}
			return out, nil
		}
	}

	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			if m == model {
				addProd(p, m, p.ID+"/"+m, "")
				break
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("没有供应商提供模型: %s", model)
	}
	return out, nil
}

func (g *Gateway) loadOf(t target) int {
	if t.Account == nil {
		return 0
	}
	return t.Account.Failures
}

func (g *Gateway) pickAccount(p *Provider) *Account {
	now := time.Now().Unix()
	var best *Account
	for i := range p.Accounts {
		a := &p.Accounts[i]
		if !a.Enabled {
			continue
		}
		if a.DisabledUntil > now {
			continue
		}
		if best == nil || a.Failures < best.Failures || (a.Failures == best.Failures && a.Weight > best.Weight) {
			best = a
		}
	}
	if best == nil && len(p.Accounts) > 0 {
		// 全部冷却时回到第一个启用的账号，避免直接失败
		for i := range p.Accounts {
			if p.Accounts[i].Enabled {
				return &p.Accounts[i]
			}
		}
	}
	return best
}

func (g *Gateway) markCool(p *Provider, a *Account) {
	if p == nil || a == nil {
		return
	}
	g.cooldownMu.Lock()
	g.cooldown[p.ID+"|"+a.ID] = time.Now().Add(time.Duration(p.CooldownSec) * time.Second)
	g.cooldownMu.Unlock()
	g.store.Update(func(c *Config) error {
		pp := c.ProviderByID(p.ID)
		if pp == nil {
			return nil
		}
		for i := range pp.Accounts {
			if pp.Accounts[i].ID == a.ID {
				pp.Accounts[i].Failures++
				if pp.Accounts[i].Failures >= 3 {
					pp.Accounts[i].DisabledUntil = time.Now().Add(time.Duration(p.CooldownSec) * time.Second).Unix()
				}
			}
		}
		return nil
	})
}

func (g *Gateway) markOK(p *Provider, a *Account) {
	if p == nil || a == nil {
		return
	}
	g.store.Update(func(c *Config) error {
		pp := c.ProviderByID(p.ID)
		if pp == nil {
			return nil
		}
		for i := range pp.Accounts {
			if pp.Accounts[i].ID == a.ID {
				pp.Accounts[i].Failures = 0
				pp.Accounts[i].DisabledUntil = 0
			}
		}
		return nil
	})
}

// ===== HTTP 服务 =====

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/health", g.handleHealth)
	mux.HandleFunc("/api/ctl", g.auth(g.handleCtl))
	mux.HandleFunc("/v1/models", g.auth(g.handleModels))
	mux.HandleFunc("/v1/chat/completions", g.auth(g.handleChat))
	mux.HandleFunc("/v1/messages", g.auth(g.handleMessages))
	mux.HandleFunc("/v1/responses", g.auth(g.handleResponses))
	mux.HandleFunc("/v1/images/generations", g.auth(g.handlePassthrough))
	mux.HandleFunc("/v1/images/edits", g.auth(g.handlePassthrough))
	mux.HandleFunc("/v1/videos", g.auth(g.handlePassthrough))
	mux.HandleFunc("/v1/videos/", g.auth(g.handlePassthrough))
	mux.HandleFunc("/", g.handleUI)
	return g.cors(mux)
}

func (g *Gateway) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := g.store.Get()
		origin := r.Header.Get("Origin")
		allow := ""
		for _, o := range cfg.Server.CORS {
			if o == "*" || o == origin {
				allow = o
				break
			}
		}
		if allow == "*" {
			if origin != "" {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			} else {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
		} else if allow != "" {
			w.Header().Set("Access-Control-Allow-Origin", allow)
		}
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, x-api-key, anthropic-version, Accept, Cache-Control, X-Requested-With")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, HEAD")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *Gateway) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := g.store.Get()
		key := cfg.Server.AuthKey
		got := ""
		if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
			got = strings.TrimSpace(a[7:])
		}
		if got == "" {
			got = r.Header.Get("x-api-key")
		}
		if key != "" && got != key {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write(renderError("openai", 401, "网关口令无效"))
			return
		}
		next(w, r)
	}
}

func (g *Gateway) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := g.store.Get()
	writeJSON(w, 200, map[string]any{
		"status": "ok", "uptime": int(time.Since(g.startedAt).Seconds()),
		"port": cfg.Server.Port, "providers": len(cfg.Providers),
		"requests": g.reqTotal.Load(),
	})
}

// handleCtl 是控制面的 HTTP 兜底通道：ctl.sh 在拿不到 unix socket 时走这里。
// 与 socket 共用同一套命令派发，鉴权用网关口令。
func (g *Gateway) handleCtl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || g.ctl == nil {
		writeJSON(w, 405, map[string]any{"ok": false, "error": "只支持 POST"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "读取请求失败"})
		return
	}
	var req ctlRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 400, map[string]any{"ok": false, "error": "参数不是合法 JSON"})
		return
	}
	if req.Cmd == "shutdown" || req.Cmd == "restart" {
		writeJSON(w, 200, map[string]any{"ok": false, "error": "该命令只允许经控制口执行"})
		return
	}
	data, derr := g.ctl.dispatch(req)
	if derr != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "error": derr.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "data": data})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	w.Write(b)
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := g.store.Get()
	now := time.Now().Unix()
	list := make([]any, 0)
	for i := range cfg.Providers {
		p := &cfg.Providers[i]
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			list = append(list, map[string]any{
				"id": p.ID + "/" + m, "object": "model", "created": now,
				"owned_by": p.Name, "provider": p.ID, "model": m,
			})
		}
	}
	for _, grp := range cfg.Groups {
		if !grp.Enabled {
			continue
		}
		list = append(list, map[string]any{
			"id": "group/" + grp.ID, "object": "model", "created": now,
			"owned_by": "路由组 · " + grp.Name, "provider": "group", "model": grp.Mode,
		})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": list})
}

func (g *Gateway) readBody(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	cfg := g.store.Get()
	var rd io.Reader = r.Body
	if cfg.Server.MaxBodyBytes > 0 {
		rd = io.LimitReader(r.Body, cfg.Server.MaxBodyBytes+1)
	}
	raw, err := io.ReadAll(rd)
	if err != nil {
		return nil, err
	}
	if cfg.Server.MaxBodyBytes > 0 && int64(len(raw)) > cfg.Server.MaxBodyBytes {
		return nil, fmt.Errorf("请求体超过上限 %d 字节", cfg.Server.MaxBodyBytes)
	}
	if cfg.Privacy.Enabled {
		if s, _ := cfg.Privacy.ScrubRaw(raw); s != nil {
			raw = s
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON: %v", err)
	}
	return m, nil
}

func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"error": "只支持 POST"})
		return
	}
	raw, err := g.readBody(w, r)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	req, err := parseOpenAIRequest(raw)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	g.serve(w, r, req)
}

func (g *Gateway) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"error": "只支持 POST"})
		return
	}
	raw, err := g.readBody(w, r)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("anthropic", 400, err.Error()))
		return
	}
	req, err := parseAnthropicRequest(raw)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("anthropic", 400, err.Error()))
		return
	}
	g.serve(w, r, req)
}

func (g *Gateway) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]any{"error": "只支持 POST"})
		return
	}
	raw, err := g.readBody(w, r)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	// Responses 语义简化：input 转 messages
	if _, ok := raw["messages"]; !ok {
		if in, ok := raw["input"]; ok {
			switch v := in.(type) {
			case string:
				raw["messages"] = []any{map[string]any{"role": "user", "content": v}}
			case []any:
				raw["messages"] = v
			}
		}
	}
	if raw["max_tokens"] == nil && raw["max_output_tokens"] != nil {
		raw["max_tokens"] = raw["max_output_tokens"]
	}
	req, err := parseOpenAIRequest(raw)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	g.serve(w, r, req)
}

// handlePassthrough 媒体类接口：同构转发到上游同名路径。
func (g *Gateway) handlePassthrough(w http.ResponseWriter, r *http.Request) {
	cfg := g.store.Get()
	var rd io.Reader = r.Body
	if cfg.Server.MaxBodyBytes > 0 {
		rd = io.LimitReader(r.Body, cfg.Server.MaxBodyBytes+1)
	}
	body, err := io.ReadAll(rd)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	model := ""
	var probe map[string]any
	if json.Unmarshal(body, &probe) == nil {
		model, _ = probe["model"].(string)
	}
	if model == "" {
		model = r.URL.Query().Get("model")
	}
	if model == "" {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, "媒体接口需要 model 字段"))
		return
	}
	targets, err := g.resolveTargets(model)
	if err != nil {
		w.WriteHeader(400)
		w.Write(renderError("openai", 400, err.Error()))
		return
	}
	t := targets[0]
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	upstream := t.Provider.BaseURL + path
	httpReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstream, bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(500)
		w.Write(renderError("openai", 500, err.Error()))
		return
	}
	g.applyHeaders(httpReq, t)
	for k, v := range r.Header {
		if k == "Authorization" || k == "X-Api-Key" || k == "Content-Length" || k == "Host" {
			continue
		}
		httpReq.Header[k] = v
	}
	resp, err := g.client.Do(httpReq)
	if err != nil {
		g.markCool(t.Provider, t.Account)
		w.WriteHeader(502)
		w.Write(renderError("openai", 502, "上游连接失败: "+err.Error()))
		return
	}
	defer resp.Body.Close()
	for k, v := range resp.Header {
		if strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
	g.ledger.Add(Entry{Time: time.Now(), Ingress: "openai", Provider: t.Provider.ID,
		Model: t.Model, Path: r.URL.Path, Status: resp.StatusCode, Kind: "media"})
}

// ===== 核心转发 =====

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, req *UnionReq) {
	g.reqTotal.Add(1)
	start := time.Now()
	targets, err := g.resolveTargets(req.Model)
	if err != nil {
		g.reqFail.Add(1)
		w.WriteHeader(400)
		w.Write(renderError(req.Ingress, 400, err.Error()))
		return
	}
	select {
	case g.sem <- struct{}{}:
		defer func() { <-g.sem }()
	default:
		w.WriteHeader(429)
		w.Write(renderError(req.Ingress, 429, "网关并发已满"))
		return
	}
	if !g.allowRate() {
		w.WriteHeader(429)
		w.Write(renderError(req.Ingress, 429, "网关限流触发"))
		return
	}

	var lastErr string
	for _, t := range targets {
		ok, retry, errMsg := g.attempt(w, r, req, t, start)
		if ok {
			g.reqOK.Add(1)
			return
		}
		lastErr = errMsg
		if !retry {
			break
		}
	}
	g.reqFail.Add(1)
	if !headerWritten(w) {
		w.WriteHeader(502)
	}
	w.Write(renderError(req.Ingress, 502, "全部上游失败: "+lastErr))
}

func headerWritten(w http.ResponseWriter) bool {
	type hint interface{ Written() bool }
	if h, ok := w.(hint); ok {
		return h.Written()
	}
	return false
}

func (g *Gateway) allowRate() bool {
	cfg := g.store.Get()
	limit := cfg.Server.RateLimitPerMin
	if limit <= 0 {
		return true
	}
	g.rlMu.Lock()
	defer g.rlMu.Unlock()
	now := time.Now()
	if now.Sub(g.rlStart) > time.Minute {
		g.rlStart = now
		g.rlCount = 0
	}
	if g.rlCount >= limit {
		return false
	}
	g.rlCount++
	return true
}

func (g *Gateway) applyHeaders(req *http.Request, t target) {
	p := t.Provider
	for k, v := range p.DefaultHeaders {
		req.Header.Set(k, v)
	}
	if t.Account != nil {
		for k, v := range t.Account.Headers {
			req.Header.Set(k, v)
		}
	}
	key := ""
	if t.Account != nil {
		key = t.Account.APIKey
	}
	switch p.SessionType {
	case "cookie":
		if t.Account != nil && t.Account.Cookie != "" {
			req.Header.Set("Cookie", t.Account.Cookie)
		}
	case "none":
	default:
		if key != "" {
			if p.Kind == "anthropic" {
				req.Header.Set("x-api-key", key)
				if req.Header.Get("anthropic-version") == "" {
					req.Header.Set("anthropic-version", "2023-06-01")
				}
			} else {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		}
	}
	if p.Kind == "anthropic" && req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
}

// attempt 尝试一个上游目标。返回 (成功, 是否可切换到下一个, 错误描述)
func (g *Gateway) attempt(w http.ResponseWriter, r *http.Request, req *UnionReq, t target, start time.Time) (bool, bool, string) {
	p := t.Provider
	var bodyObj map[string]any
	var urlPath string

	if p.Kind == "custom" && p.Template != nil {
		return g.attemptTemplate(w, r, req, t, start)
	}

	if p.Kind == "anthropic" {
		bodyObj = buildAnthropicBody(req, t.Model, req.Stream)
		urlPath = "/messages"
	} else {
		bodyObj = buildOpenAIBody(req, t.Model, req.Stream)
		urlPath = "/chat/completions"
	}
	bodyBytes, _ := json.Marshal(bodyObj)
	upstream := p.BaseURL + urlPath
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(bodyBytes))
	if err != nil {
		return false, false, err.Error()
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	g.applyHeaders(httpReq, t)

	client := g.client
	if req.Stream {
		client = g.stream
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		g.markCool(p, t.Account)
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: urlPath, Status: 0, Err: err.Error(), Switched: true})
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
			Path: urlPath, Status: resp.StatusCode, Err: truncate(string(errBody), 200), Switched: retry})
		if !retry {
			w.WriteHeader(resp.StatusCode)
			w.Write(errBody)
			return true, false, ""
		}
		return false, true, fmt.Sprintf("上游 %d", resp.StatusCode)
	}

	g.markOK(p, t.Account)

	if req.Stream {
		var out sink
		if req.Ingress == "anthropic" {
			out = newAnthropicSink(w, req.Model)
		} else {
			out = newOpenAISink(w, req.Model)
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(200)
		out.Start()
		res, perr := pumpStream(p.Kind, resp, out, req.Model)
		if perr != nil && perr != errStop {
			out.Fail(perr.Error())
		}
		reason := "stop"
		pt, ct := 0, 0
		if res != nil {
			if res.FinishReason != "" {
				reason = res.FinishReason
			}
			pt, ct = res.PromptTokens, res.CompletionTokens
		}
		out.Close(reason, pt, ct)
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: urlPath, Status: 200, PromptTokens: pt, CompletionTokens: ct, Stream: true})
		return true, false, ""
	}

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, true, "读取上游响应失败"
	}
	var res *UpstreamResult
	if p.Kind == "anthropic" {
		res, err = parseAnthropicResponse(rawBody)
	} else {
		res, err = parseOpenAIResponse(rawBody)
	}
	if err != nil {
		g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
			Path: urlPath, Status: 200, Err: err.Error()})
		w.WriteHeader(502)
		w.Write(renderError(req.Ingress, 502, err.Error()))
		return true, false, ""
	}
	var out []byte
	if req.Ingress == "anthropic" {
		out = renderAnthropicResponse(res, req.Model)
	} else {
		out = renderOpenAIResponse(res, req.Model)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	w.Write(out)
	g.ledger.Add(Entry{Time: start, Ingress: req.Ingress, Provider: p.ID, Model: t.Model,
		Path: urlPath, Status: 200, PromptTokens: res.PromptTokens, CompletionTokens: res.CompletionTokens})
	return true, false, ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (g *Gateway) ListenAddr() string {
	cfg := g.store.Get()
	return fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
}

func (g *Gateway) Start() error {
	addr := g.ListenAddr()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: g.Handler(), ReadHeaderTimeout: 15 * time.Second}
	log.Printf("网关照听 %s", addr)
	return srv.Serve(ln)
}

var errNoUpstream = errors.New("no upstream")
