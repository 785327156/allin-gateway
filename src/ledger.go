package main

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type Entry struct {
	Time             time.Time `json:"t"`
	Ingress          string    `json:"ingress"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	Path             string    `json:"path"`
	Status           int       `json:"status"`
	PromptTokens     int       `json:"pt,omitempty"`
	CompletionTokens int       `json:"ct,omitempty"`
	Stream           bool      `json:"stream,omitempty"`
	Switched         bool      `json:"switched,omitempty"`
	Kind             string    `json:"kind,omitempty"`
	Err              string    `json:"err,omitempty"`
	DurMs            int64     `json:"durMs,omitempty"`
}

type Ledger struct {
	mu        sync.Mutex
	path      string
	cache     []Entry
	cacheSize int64
	cacheMod  time.Time
}

func NewLedger(path string) *Ledger {
	os.MkdirAll(filepath.Dir(path), 0700)
	return &Ledger{path: path}
}

func (l *Ledger) Add(e Entry) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return
	}
	f.Write(append(b, '\n'))
	f.Close()
}

func (l *Ledger) readAll() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := os.Stat(l.path)
	if err != nil {
		l.cache = nil
		l.cacheSize, l.cacheMod = 0, time.Time{}
		return nil
	}
	if l.cache != nil && st.Size() == l.cacheSize && st.ModTime().Equal(l.cacheMod) {
		return l.cache
	}
	f, err := os.Open(l.path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	l.cache = out
	l.cacheSize = st.Size()
	l.cacheMod = st.ModTime()
	return out
}

func (l *Ledger) Recent(n int) []Entry {
	all := l.readAll()
	if n <= 0 || n > len(all) {
		n = len(all)
	}
	out := make([]Entry, 0, n)
	for i := len(all) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, all[i])
	}
	return out
}

type dayStat struct {
	Day        string `json:"day"`
	Requests   int    `json:"requests"`
	Prompt     int    `json:"prompt"`
	Completion int    `json:"completion"`
	Failures   int    `json:"failures"`
}

func (l *Ledger) Summary(days int) map[string]any {
	if days <= 0 {
		days = 7
	}
	all := l.readAll()
	byDay := map[string]*dayStat{}
	order := make([]string, 0, days)
	for i := days - 1; i >= 0; i-- {
		d := time.Now().AddDate(0, 0, -i).Format("2006-01-02")
		byDay[d] = &dayStat{Day: d}
		order = append(order, d)
	}
	total := &dayStat{Day: "total"}
	byProvider := map[string]int{}
	for _, e := range all {
		d := e.Time.Format("2006-01-02")
		st, ok := byDay[d]
		if !ok {
			continue
		}
		st.Requests++
		st.Prompt += e.PromptTokens
		st.Completion += e.CompletionTokens
		if e.Status >= 400 || e.Err != "" {
			st.Failures++
		}
		total.Requests++
		total.Prompt += e.PromptTokens
		total.Completion += e.CompletionTokens
		if e.Status >= 400 || e.Err != "" {
			total.Failures++
		}
		if e.Provider != "" {
			byProvider[e.Provider]++
		}
	}
	list := make([]dayStat, 0, len(order))
	for _, d := range order {
		list = append(list, *byDay[d])
	}
	return map[string]any{
		"days": list, "total": total, "byProvider": byProvider,
		"today": byDay[time.Now().Format("2006-01-02")],
	}
}

func (l *Ledger) Trim(keepDays int) int {
	if keepDays <= 0 {
		return 0
	}
	all := l.readAll()
	cut := time.Now().AddDate(0, 0, -keepDays)
	kept := all[:0]
	removed := 0
	for _, e := range all {
		if e.Time.After(cut) {
			kept = append(kept, e)
		} else {
			removed++
		}
	}
	if removed == 0 {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	tmp := l.path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0
	}
	w := bufio.NewWriter(f)
	for _, e := range kept {
		b, _ := json.Marshal(e)
		w.Write(append(b, '\n'))
	}
	w.Flush()
	f.Close()
	os.Rename(tmp, l.path)
	return removed
}

func (l *Ledger) CSV() string {
	all := l.readAll()
	var sb []byte
	buf := &sliceWriter{&sb}
	w := csv.NewWriter(buf)
	w.Write([]string{"time", "ingress", "provider", "model", "path", "status", "prompt_tokens", "completion_tokens", "stream", "switched", "err"})
	for _, e := range all {
		w.Write([]string{
			e.Time.Format(time.RFC3339), e.Ingress, e.Provider, e.Model, e.Path,
			strconv.Itoa(e.Status), strconv.Itoa(e.PromptTokens), strconv.Itoa(e.CompletionTokens),
			fmt.Sprint(e.Stream), fmt.Sprint(e.Switched), e.Err,
		})
	}
	w.Flush()
	return string(sb)
}

type sliceWriter struct{ b *[]byte }

func (s *sliceWriter) Write(p []byte) (int, error) {
	*s.b = append(*s.b, p...)
	return len(p), nil
}
