package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ===== 数据结构 =====

type ServerConfig struct {
	Host              string   `json:"host"`
	Port              int      `json:"port"`
	AuthKey           string   `json:"authKey"`
	CORS              []string `json:"corsAllow"`
	MaxBodyBytes      int64    `json:"maxBodyBytes"`
	RequestTimeoutSec int      `json:"requestTimeoutSec"`
	ConnectTimeoutSec int      `json:"connectTimeoutSec"`
	MaxConcurrent     int      `json:"maxConcurrent"`
	RateLimitPerMin   int      `json:"rateLimitPerMin"`
	LedgerKeepDays    int      `json:"ledgerKeepDays"`
	Autostart         bool     `json:"autostart"`
	Watchdog          bool     `json:"watchdog"`
	IntervalSec       int      `json:"intervalSec"`
	RunAsUID          int      `json:"runAsUid"`
}

type PrivacyConfig struct {
	Enabled    bool     `json:"enabled"`
	MaskKeys   bool     `json:"maskKeys"`
	MaskEmails bool     `json:"maskEmails"`
	MaskPhones bool     `json:"maskPhones"`
	Patterns   []string `json:"patterns"`
}

type Account struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	APIKey        string            `json:"apiKey,omitempty"`
	Cookie        string            `json:"cookie,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Enabled       bool              `json:"enabled"`
	Weight        int               `json:"weight"`
	DisabledUntil int64             `json:"disabledUntil,omitempty"`
	Failures      int               `json:"failures,omitempty"`
	Note          string            `json:"note,omitempty"`
}

type ReqTemplate struct {
	URL                  string            `json:"url"`
	Method               string            `json:"method"`
	Headers              map[string]string `json:"headers,omitempty"`
	Body                 string            `json:"body,omitempty"`
	ResponsePath         string            `json:"responsePath,omitempty"`
	StreamPath           string            `json:"streamPath,omitempty"`
	PromptTokensPath     string            `json:"promptTokensPath,omitempty"`
	CompletionTokensPath string            `json:"completionTokensPath,omitempty"`
	UsageJSONPath        string            `json:"usageJsonPath,omitempty"`
}

type Provider struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Kind           string            `json:"kind"` // openai | anthropic | custom
	BaseURL        string            `json:"baseURL"`
	Models         []string          `json:"models"`
	Enabled        bool              `json:"enabled"`
	Weight         int               `json:"weight"`
	CooldownSec    int               `json:"cooldownSec"`
	SessionType    string            `json:"sessionType"` // none | bearer | cookie
	DefaultHeaders map[string]string `json:"defaultHeaders,omitempty"`
	Accounts       []Account         `json:"accounts"`
	Template       *ReqTemplate      `json:"template,omitempty"`
	ProbePath      string            `json:"probePath,omitempty"`
}

type Group struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Mode    string   `json:"mode"` // failover | roundrobin | least
	Enabled bool     `json:"enabled"`
	Members []Member `json:"members"`
}

type Member struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type Config struct {
	Server    ServerConfig  `json:"server"`
	Privacy   PrivacyConfig `json:"privacy"`
	Providers []Provider    `json:"providers"`
	Groups    []Group       `json:"groups"`
}

// ===== 默认值 =====

func DefaultConfig() Config {
	return Config{
		Server: ServerConfig{
			Host:              "0.0.0.0",
			Port:              7878,
			AuthKey:           randomKey(24),
			CORS:              []string{"*"},
			MaxBodyBytes:      0,
			RequestTimeoutSec: 120,
			ConnectTimeoutSec: 30,
			MaxConcurrent:     64,
			RateLimitPerMin:   0,
			LedgerKeepDays:    30,
			Autostart:         true,
			Watchdog:          true,
			IntervalSec:       60,
			RunAsUID:          2000,
		},
		Privacy:   PrivacyConfig{Enabled: true, MaskKeys: true, MaskEmails: true, MaskPhones: true},
		Providers: []Provider{},
		Groups:    []Group{},
	}
}

func randomKey(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "allin" + time.Now().Format("150405")
	}
	return hex.EncodeToString(b)
}

// ===== 读写 =====

type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

// LedgerPath 返回账本文件路径（与配置文件同目录）。
func (s *Store) LedgerPath() string {
	return filepath.Join(filepath.Dir(s.path), "ledger.jsonl")
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := s.Load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cfg := DefaultConfig()
		s.mu.Lock()
		s.cfg = cfg
		s.mu.Unlock()
		return s.saveLocked(cfg)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return err
	}
	def := DefaultConfig()
	normalize(&cfg, def)
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	// 载入即写哨兵，保证脚本在网关刚起来时就能读到开关与端口
	s.writeState(cfg)
	return nil
}

func normalize(c *Config, d Config) {
	if c.Server.Host == "" {
		c.Server.Host = d.Server.Host
	}
	if c.Server.Port == 0 {
		c.Server.Port = d.Server.Port
	}
	if c.Server.AuthKey == "" {
		c.Server.AuthKey = d.Server.AuthKey
	}
	if c.Server.RequestTimeoutSec <= 0 {
		c.Server.RequestTimeoutSec = d.Server.RequestTimeoutSec
	}
	if c.Server.ConnectTimeoutSec <= 0 {
		c.Server.ConnectTimeoutSec = d.Server.ConnectTimeoutSec
	}
	if c.Server.MaxConcurrent <= 0 {
		c.Server.MaxConcurrent = d.Server.MaxConcurrent
	}
	if c.Server.LedgerKeepDays <= 0 {
		c.Server.LedgerKeepDays = d.Server.LedgerKeepDays
	}
	if c.Server.IntervalSec <= 0 {
		c.Server.IntervalSec = d.Server.IntervalSec
	}
	if len(c.Server.CORS) == 0 {
		c.Server.CORS = d.Server.CORS
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Kind == "" {
			p.Kind = "openai"
		}
		if p.SessionType == "" {
			p.SessionType = "bearer"
		}
		if p.CooldownSec <= 0 {
			p.CooldownSec = 60
		}
		if p.Weight <= 0 {
			p.Weight = 1
		}
		if p.Accounts == nil {
			p.Accounts = []Account{}
		}
		for j := range p.Accounts {
			if p.Accounts[j].Weight <= 0 {
				p.Accounts[j].Weight = 1
			}
		}
		if p.BaseURL != "" {
			p.BaseURL = strings.TrimRight(p.BaseURL, "/")
		}
	}
}

// SettingsStatePath 返回给脚本读的哨兵文件路径。
func (s *Store) SettingsStatePath() string {
	return filepath.Join(filepath.Dir(s.path), "settings.state")
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func (s *Store) writeState(cfg Config) {
	var sb strings.Builder
	sb.WriteString("autostart=" + boolStr(cfg.Server.Autostart) + "\n")
	sb.WriteString("watchdog=" + boolStr(cfg.Server.Watchdog) + "\n")
	sb.WriteString(fmt.Sprintf("interval=%d\n", cfg.Server.IntervalSec))
	sb.WriteString(fmt.Sprintf("port=%d\n", cfg.Server.Port))
	sb.WriteString(fmt.Sprintf("runAsUid=%d\n", cfg.Server.RunAsUID))
	_ = os.WriteFile(s.SettingsStatePath(), []byte(sb.String()), 0644)
}

func (s *Store) saveLocked(cfg Config) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.writeState(cfg)
	return nil
}

func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Store) Save(cfg Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = cfg
	return s.saveLocked(cfg)
}

func (s *Store) Update(fn func(*Config) error) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.cfg
	if err := fn(&cfg); err != nil {
		return cfg, err
	}
	normalize(&cfg, DefaultConfig())
	if err := s.saveLocked(cfg); err != nil {
		return cfg, err
	}
	s.cfg = cfg
	return cfg, nil
}

// ===== 查找辅助 =====

func (c Config) ProviderByID(id string) *Provider {
	for i := range c.Providers {
		if c.Providers[i].ID == id {
			return &c.Providers[i]
		}
	}
	return nil
}

func (c Config) GroupByID(id string) *Group {
	for i := range c.Groups {
		if c.Groups[i].ID == id {
			return &c.Groups[i]
		}
	}
	return nil
}

// PublicView 去掉敏感字段，供 WebUI 列表使用。
func (c Config) PublicView() map[string]any {
	type acct struct {
		ID            string            `json:"id"`
		Name          string            `json:"name"`
		Enabled       bool              `json:"enabled"`
		Weight        int               `json:"weight"`
		Failures      int               `json:"failures"`
		DisabledUntil int64             `json:"disabledUntil"`
		HasKey        bool              `json:"hasKey"`
		HasCookie     bool              `json:"hasCookie"`
		KeyHint       string            `json:"keyHint"`
		Note          string            `json:"note"`
		Headers       map[string]string `json:"headers,omitempty"`
	}
	out := map[string]any{}
	provs := make([]map[string]any, 0, len(c.Providers))
	for _, p := range c.Providers {
		as := make([]acct, 0, len(p.Accounts))
		for _, a := range p.Accounts {
			hint := ""
			if a.APIKey != "" {
				hint = maskHint(a.APIKey)
			}
			as = append(as, acct{a.ID, a.Name, a.Enabled, a.Weight, a.Failures, a.DisabledUntil,
				a.APIKey != "", a.Cookie != "", hint, a.Note, a.Headers})
		}
		provs = append(provs, map[string]any{
			"id": p.ID, "name": p.Name, "kind": p.Kind, "baseURL": p.BaseURL,
			"models": p.Models, "enabled": p.Enabled, "weight": p.Weight,
			"cooldownSec": p.CooldownSec, "sessionType": p.SessionType,
			"defaultHeaders": p.DefaultHeaders, "accounts": as,
			"template": p.Template, "probePath": p.ProbePath,
		})
	}
	out["providers"] = provs
	out["groups"] = c.Groups
	out["server"] = map[string]any{
		"host": c.Server.Host, "port": c.Server.Port,
		"authKeyHint":  maskHint(c.Server.AuthKey),
		"maxBodyBytes": c.Server.MaxBodyBytes, "requestTimeoutSec": c.Server.RequestTimeoutSec,
		"connectTimeoutSec": c.Server.ConnectTimeoutSec, "maxConcurrent": c.Server.MaxConcurrent,
		"rateLimitPerMin": c.Server.RateLimitPerMin, "ledgerKeepDays": c.Server.LedgerKeepDays,
		"corsAllow": c.Server.CORS, "autostart": c.Server.Autostart,
		"watchdog": c.Server.Watchdog, "intervalSec": c.Server.IntervalSec,
		"runAsUid": c.Server.RunAsUID,
	}
	out["privacy"] = c.Privacy
	return out
}

func maskHint(s string) string {
	if len(s) <= 6 {
		if len(s) == 0 {
			return ""
		}
		return strings.Repeat("*", len(s))
	}
	return s[:3] + "****" + s[len(s)-3:]
}
