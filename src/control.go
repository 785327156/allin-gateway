package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type ctlRequest struct {
	Cmd      string          `json:"cmd"`
	ID       string          `json:"id,omitempty"`
	Provider json.RawMessage `json:"provider,omitempty"`
	Group    json.RawMessage `json:"group,omitempty"`
	Server   json.RawMessage `json:"server,omitempty"`
	Privacy  json.RawMessage `json:"privacy,omitempty"`
	Text     string          `json:"text,omitempty"`
	Value    string          `json:"value,omitempty"`
	Days     int             `json:"days,omitempty"`
	N        int             `json:"n,omitempty"`
	Key      string          `json:"key,omitempty"`
}

type ctlResponse struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type Control struct {
	gw       *Gateway
	store    *Store
	sock     string
	logFile  string
	onStop   func()
	stopOnce sync.Once
}

func NewControl(gw *Gateway, st *Store, sock, logFile string, onStop func()) *Control {
	return &Control{gw: gw, store: st, sock: sock, logFile: logFile, onStop: onStop}
}

func (c *Control) Serve() error {
	os.MkdirAll(filepath.Dir(c.sock), 0700)
	os.Remove(c.sock)
	ln, err := net.Listen("unix", c.sock)
	if err != nil {
		return err
	}
	os.Chmod(c.sock, 0600)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go c.handle(conn)
	}
}

func (c *Control) handle(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(60 * time.Second))
	rd := bufio.NewReaderSize(conn, 1<<20)
	line, err := rd.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req ctlRequest
	if err := json.Unmarshal(line, &req); err != nil {
		writeCtl(conn, ctlResponse{Error: "请求不是合法 JSON: " + err.Error()})
		return
	}
	data, err := c.dispatch(req)
	if err != nil {
		writeCtl(conn, ctlResponse{Error: err.Error()})
		return
	}
	writeCtl(conn, ctlResponse{OK: true, Data: data})
}

func writeCtl(w io.Writer, r ctlResponse) {
	b, _ := json.Marshal(r)
	w.Write(append(b, '\n'))
}

func (c *Control) dispatch(req ctlRequest) (any, error) {
	switch req.Cmd {
	case "status":
		return c.status(), nil
	case "config.get":
		return c.store.Get().PublicView(), nil
	case "provider.save":
		return c.saveProvider(req.Provider)
	case "provider.delete":
		if req.ID == "" {
			return nil, fmt.Errorf("缺少 id")
		}
		_, err := c.store.Update(func(cfg *Config) error {
			out := cfg.Providers[:0]
			for _, p := range cfg.Providers {
				if p.ID != req.ID {
					out = append(out, p)
				}
			}
			cfg.Providers = out
			grps := cfg.Groups[:0]
			for _, g := range cfg.Groups {
				ms := g.Members[:0]
				for _, m := range g.Members {
					if m.Provider != req.ID {
						ms = append(ms, m)
					}
				}
				g.Members = ms
				grps = append(grps, g)
			}
			cfg.Groups = grps
			return nil
		})
		return map[string]any{"deleted": req.ID}, err
	case "provider.test":
		return c.testProvider(req.ID)
	case "provider.fetchModels":
		return c.fetchModels(req.ID)
	case "group.save":
		return c.saveGroup(req.Group)
	case "group.delete":
		_, err := c.store.Update(func(cfg *Config) error {
			out := cfg.Groups[:0]
			for _, g := range cfg.Groups {
				if g.ID != req.ID {
					out = append(out, g)
				}
			}
			cfg.Groups = out
			return nil
		})
		return map[string]any{"deleted": req.ID}, err
	case "usage.summary":
		d := req.Days
		if d <= 0 {
			d = 7
		}
		return c.gw.ledger.Summary(d), nil
	case "usage.recent":
		n := req.N
		if n <= 0 {
			n = 50
		}
		return c.gw.ledger.Recent(n), nil
	case "usage.csv":
		return map[string]any{"csv": c.gw.ledger.CSV()}, nil
	case "usage.trim":
		return map[string]any{"removed": c.gw.ledger.Trim(c.store.Get().Server.LedgerKeepDays)}, nil
	case "settings.get":
		srv := c.store.Get().Server
		return map[string]any{
			"autostart": srv.Autostart, "watchdog": srv.Watchdog,
			"interval": srv.IntervalSec, "port": srv.Port, "runAsUid": srv.RunAsUID,
		}, nil
	case "settings.set":
		var in struct {
			Autostart *bool `json:"autostart"`
			Watchdog  *bool `json:"watchdog"`
			Interval  *int  `json:"interval"`
		}
		if err := json.Unmarshal(req.Server, &in); err != nil {
			return nil, err
		}
		if in.Interval != nil && (*in.Interval < 10 || *in.Interval > 3600) {
			return nil, fmt.Errorf("守护间隔需在 10-3600 秒之间")
		}
		_, err := c.store.Update(func(cfg *Config) error {
			if in.Autostart != nil {
				cfg.Server.Autostart = *in.Autostart
			}
			if in.Watchdog != nil {
				cfg.Server.Watchdog = *in.Watchdog
			}
			if in.Interval != nil {
				cfg.Server.IntervalSec = *in.Interval
			}
			return nil
		})
		return map[string]any{"saved": true}, err
	case "privacy.preview":
		return c.store.Get().Privacy.PreviewMask(req.Text), nil
	case "privacy.save":
		var p PrivacyConfig
		if err := json.Unmarshal(req.Privacy, &p); err != nil {
			return nil, err
		}
		_, err := c.store.Update(func(cfg *Config) error { cfg.Privacy = p; return nil })
		return map[string]any{"saved": true}, err
	case "server.save":
		// 只覆盖请求里出现的字段：面板改端口时只带 port，
		// 不能被零值把 autostart/watchdog 这类开关顺手清掉。
		var patch serverPatch
		if err := json.Unmarshal(req.Server, &patch); err != nil {
			return nil, err
		}
		old := c.store.Get().Server
		merged := mergeServerPatch(old, patch)
		_, err := c.store.Update(func(cfg *Config) error { cfg.Server = merged; return nil })
		return map[string]any{
			"saved":       true,
			"needRestart": merged.Port != old.Port || merged.Host != old.Host,
		}, err
	case "authKey.set":
		key := strings.TrimSpace(req.Key)
		if key == "" {
			key = randomKey(24)
		}
		_, err := c.store.Update(func(cfg *Config) error { cfg.Server.AuthKey = key; return nil })
		return map[string]any{"authKey": key}, err
	case "authKey.get":
		return map[string]any{"authKey": c.store.Get().Server.AuthKey}, nil
	case "reload":
		if err := c.store.Load(); err != nil {
			return nil, err
		}
		return map[string]any{"reloaded": true}, nil
	case "logs.tail":
		n := req.N
		if n <= 0 {
			n = 100
		}
		return map[string]any{"lines": tailFile(c.logFile, n)}, nil
	case "curl.parse":
		parsed, err := ParseCurl(req.Text)
		if err != nil {
			return nil, err
		}
		return map[string]any{"parsed": parsed, "template": BuildTemplateFromCurl(parsed)}, nil
	case "selftest":
		return c.selftest(), nil
	case "shutdown":
		go func() {
			time.Sleep(200 * time.Millisecond)
			if c.onStop != nil {
				c.onStop()
			}
			os.Exit(0)
		}()
		return map[string]any{"stopping": true}, nil
	}
	return nil, fmt.Errorf("未知命令: %s", req.Cmd)
}

func (c *Control) status() map[string]any {
	cfg := c.store.Get()
	pid := os.Getpid()
	return map[string]any{
		"pid": pid, "uptime": int(time.Since(c.gw.startedAt).Seconds()),
		"host": cfg.Server.Host, "port": cfg.Server.Port,
		"providers": len(cfg.Providers), "groups": len(cfg.Groups),
		"requests": c.gw.reqTotal.Load(), "ok": c.gw.reqOK.Load(), "fail": c.gw.reqFail.Load(),
		"authKeyHint": maskHint(cfg.Server.AuthKey),
		"today":       c.gw.ledger.Summary(1)["today"],
		"socket":      c.sock, "version": Version,
	}
}

func (c *Control) saveProvider(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("缺少 provider")
	}
	var p Provider
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.ID == "" {
		p.ID = "p_" + randomID(8)
	}
	_, err := c.store.Update(func(cfg *Config) error {
		for i := range cfg.Providers {
			if cfg.Providers[i].ID == p.ID {
				// 保留未提交的密钥/会话（前端只回传提示）
				for j := range p.Accounts {
					keepSecret(&p.Accounts[j], cfg.Providers[i].Accounts)
				}
				cfg.Providers[i] = p
				return nil
			}
		}
		for j := range p.Accounts {
			if p.Accounts[j].ID == "" {
				p.Accounts[j].ID = "a_" + randomID(6)
			}
		}
		cfg.Providers = append(cfg.Providers, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"saved": p.ID}, nil
}

func keepSecret(a *Account, old []Account) {
	if a.ID == "" {
		a.ID = "a_" + randomID(6)
	}
	if a.APIKey != "" || a.Cookie != "" || len(a.Headers) > 0 {
		return
	}
	for _, o := range old {
		if o.ID == a.ID {
			a.APIKey = o.APIKey
			a.Cookie = o.Cookie
			if len(a.Headers) == 0 {
				a.Headers = o.Headers
			}
			return
		}
	}
}

func (c *Control) saveGroup(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("缺少 group")
	}
	var g Group
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	if g.ID == "" {
		g.ID = "g_" + randomID(6)
	}
	if g.Mode == "" {
		g.Mode = "failover"
	}
	_, err := c.store.Update(func(cfg *Config) error {
		for i := range cfg.Groups {
			if cfg.Groups[i].ID == g.ID {
				cfg.Groups[i] = g
				return nil
			}
		}
		cfg.Groups = append(cfg.Groups, g)
		return nil
	})
	return map[string]any{"saved": g.ID}, err
}

func (c *Control) findProvider(id string) (*Provider, error) {
	cfg := c.store.Get()
	p := cfg.ProviderByID(id)
	if p == nil {
		return nil, fmt.Errorf("供应商不存在: %s", id)
	}
	return p, nil
}

func (c *Control) fetchModels(id string) (any, error) {
	p, err := c.findProvider(id)
	if err != nil {
		return nil, err
	}
	acc := Account{}
	if len(p.Accounts) > 0 {
		acc = p.Accounts[0]
	}
	url := p.BaseURL + "/models"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	t := target{Provider: p, Account: &acc}
	c.gw.applyHeaders(req, t)
	if req.Header.Get("Authorization") == "" && acc.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+acc.APIKey)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取模型失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("上游 %d: %s", resp.StatusCode, truncate(string(raw), 300))
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("上游返回不是 JSON")
	}
	var ids []string
	if arr, ok := v["data"].([]any); ok {
		for _, it := range arr {
			if m, ok := it.(map[string]any); ok {
				if s, ok := m["id"].(string); ok {
					ids = append(ids, s)
				}
			}
		}
	} else if arr, ok := v["models"].([]any); ok {
		for _, it := range arr {
			if m, ok := it.(map[string]any); ok {
				if s, ok := m["id"].(string); ok {
					ids = append(ids, s)
				} else if s, ok := m["name"].(string); ok {
					ids = append(ids, s)
				}
			}
		}
	}
	return map[string]any{"models": ids, "count": len(ids)}, nil
}

func (c *Control) testProvider(id string) (any, error) {
	p, err := c.findProvider(id)
	if err != nil {
		return nil, err
	}
	model := ""
	if len(p.Models) > 0 {
		model = p.Models[0]
	}
	acc := Account{}
	if len(p.Accounts) > 0 {
		acc = p.Accounts[0]
	}
	start := time.Now()
	var bodyObj map[string]any
	var urlPath string
	if p.Kind == "anthropic" {
		bodyObj = map[string]any{"model": model, "max_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": "ping"}}}
		urlPath = "/messages"
	} else {
		bodyObj = map[string]any{"model": model, "max_tokens": 16,
			"messages": []any{map[string]any{"role": "user", "content": "ping"}}}
		urlPath = "/chat/completions"
	}
	b, _ := json.Marshal(bodyObj)
	url := p.BaseURL + urlPath
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(string(b)))
	req.Header.Set("Content-Type", "application/json")
	c.gw.applyHeaders(req, target{Provider: p, Account: &acc})
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error(), "ms": time.Since(start).Milliseconds()}, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return map[string]any{
		"ok": resp.StatusCode < 400, "status": resp.StatusCode,
		"ms": time.Since(start).Milliseconds(), "body": truncate(string(raw), 600),
	}, nil
}

func (c *Control) selftest() map[string]any {
	cfg := c.store.Get()
	addr := fmt.Sprintf("127.0.0.1:%d", cfg.Server.Port)
	start := time.Now()
	hc := &http.Client{Timeout: 3 * time.Second}
	resp, err := hc.Get("http://" + addr + "/api/health")
	ok := false
	detail := ""
	if err != nil {
		detail = err.Error()
	} else {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		ok = resp.StatusCode == 200
		detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return map[string]any{
		"listen": addr, "ok": ok, "detail": detail,
		"ms":        time.Since(start).Milliseconds(),
		"providers": len(cfg.Providers), "authKeyHint": maskHint(cfg.Server.AuthKey),
	}
}

func tailFile(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return []string{"(日志文件暂不存在) " + path}
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// CallControl 以客户端身份调用控制 socket。
func CallControl(sock string, req ctlRequest, timeout time.Duration) (*ctlResponse, error) {
	conn, err := net.DialTimeout("unix", sock, timeout)
	if err != nil {
		return nil, fmt.Errorf("连接控制口失败（网关可能未运行）: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	b, _ := json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	rd := bufio.NewReaderSize(conn, 8<<20)
	line, err := rd.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, fmt.Errorf("读取控制口响应失败: %v", err)
	}
	var resp ctlResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// serverPatch 用指针区分「没传」与「传了零值」，避免局部更新把开关清空。
type serverPatch struct {
	Host              *string  `json:"host"`
	Port              *int     `json:"port"`
	AuthKey           *string  `json:"authKey"`
	CORS              []string `json:"corsAllow"`
	MaxBodyBytes      *int64   `json:"maxBodyBytes"`
	RequestTimeoutSec *int     `json:"requestTimeoutSec"`
	ConnectTimeoutSec *int     `json:"connectTimeoutSec"`
	MaxConcurrent     *int     `json:"maxConcurrent"`
	RateLimitPerMin   *int     `json:"rateLimitPerMin"`
	LedgerKeepDays    *int     `json:"ledgerKeepDays"`
	Autostart         *bool    `json:"autostart"`
	Watchdog          *bool    `json:"watchdog"`
	IntervalSec       *int     `json:"intervalSec"`
	RunAsUID          *int     `json:"runAsUid"`
}

func mergeServerPatch(old ServerConfig, p serverPatch) ServerConfig {
	if p.Host != nil && *p.Host != "" {
		old.Host = *p.Host
	}
	if p.Port != nil && *p.Port != 0 {
		old.Port = *p.Port
	}
	if p.AuthKey != nil && *p.AuthKey != "" {
		old.AuthKey = *p.AuthKey
	}
	if p.CORS != nil {
		old.CORS = p.CORS
	}
	if p.MaxBodyBytes != nil {
		old.MaxBodyBytes = *p.MaxBodyBytes
	}
	if p.RequestTimeoutSec != nil && *p.RequestTimeoutSec > 0 {
		old.RequestTimeoutSec = *p.RequestTimeoutSec
	}
	if p.ConnectTimeoutSec != nil && *p.ConnectTimeoutSec > 0 {
		old.ConnectTimeoutSec = *p.ConnectTimeoutSec
	}
	if p.MaxConcurrent != nil && *p.MaxConcurrent > 0 {
		old.MaxConcurrent = *p.MaxConcurrent
	}
	if p.RateLimitPerMin != nil {
		old.RateLimitPerMin = *p.RateLimitPerMin
	}
	if p.LedgerKeepDays != nil && *p.LedgerKeepDays > 0 {
		old.LedgerKeepDays = *p.LedgerKeepDays
	}
	if p.Autostart != nil {
		old.Autostart = *p.Autostart
	}
	if p.Watchdog != nil {
		old.Watchdog = *p.Watchdog
	}
	if p.IntervalSec != nil && *p.IntervalSec > 0 {
		old.IntervalSec = *p.IntervalSec
	}
	if p.RunAsUID != nil && *p.RunAsUID > 0 {
		old.RunAsUID = *p.RunAsUID
	}
	return old
}
