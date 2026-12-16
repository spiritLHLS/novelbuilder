// Package dshbridge carries bounded, owner-scoped model calls to an outbound
// desktop connection. It never receives provider credentials or holds DB locks.
package dshbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrOffline = errors.New("本机 DSH 模型未连接，请在 DSH 创作工作区重新连接或恢复服务器模型")
	ErrStale   = errors.New("DSH 连接或请求已失效")
	ErrBusy    = errors.New("本机 DSH 模型请求队列已满")
)

const (
	MaxInputBytes  = 4 << 20
	MaxOutputBytes = 2 << 20
	heartbeatTTL   = 45 * time.Second
	maxPending     = 8
)

type Model struct {
	Provider        string `json:"provider"`
	ID              string `json:"id"`
	Name            string `json:"name"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	ContextWindow   int    `json:"context_window"`
	MaxTokens       int    `json:"max_tokens"`
}

func (m Model) Validate() error {
	if m.Provider == "" || len(m.Provider) > 200 || m.ID == "" || len(m.ID) > 200 || len(m.Name) > 200 || len(m.ReasoningEffort) > 80 || m.ContextWindow < 1024 || m.ContextWindow > 10_000_000 || m.MaxTokens < 1 || m.MaxTokens > 262144 {
		return errors.New("invalid DSH model metadata")
	}
	return nil
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type Request struct {
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	ID              string    `json:"id"`
	Model           string    `json:"model"`
	Messages        []Message `json:"messages"`
	MaxTokens       int       `json:"max_tokens"`
	Temperature     *float64  `json:"temperature,omitempty"`
	Stop            []string  `json:"stop,omitempty"`
}
type Result struct {
	ID           string `json:"id"`
	Content      string `json:"content"`
	Error        string `json:"error,omitempty"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	FinishReason string `json:"finish_reason,omitempty"`
}
type Poll struct {
	Active  []string `json:"active"`
	Request *Request `json:"request,omitempty"`
}
type pending struct {
	request Request
	result  chan Result
	claimed bool
}
type connection struct {
	owner, lease, runtimeKey string
	model                    Model
	seen                     time.Time
	wake                     chan struct{}
	requests                 map[string]*pending
	order                    []string
	polling                  bool
}
type Manager struct {
	mu     sync.Mutex
	owners map[string]*connection
	keys   map[string]*connection
}

func New() *Manager {
	return &Manager{owners: map[string]*connection{}, keys: map[string]*connection{}}
}

func (m *Manager) Authorized(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.keys[key]
	return c != nil && time.Since(c.seen) <= heartbeatTTL
}
func randomID() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func notify(c *connection) {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) closeLocked(c *connection) {
	delete(m.keys, c.runtimeKey)
	if m.owners[c.owner] == c {
		delete(m.owners, c.owner)
	}
	for id, p := range c.requests {
		p.result <- Result{ID: id, Error: "OFFLINE"}
		delete(c.requests, id)
	}
	notify(c)
}

func (m *Manager) Connect(owner string, model Model) (string, error) {
	if owner == "" {
		return "", ErrStale
	}
	if err := model.Validate(); err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.owners {
		if time.Since(c.seen) > heartbeatTTL {
			m.closeLocked(c)
		}
	}
	if c := m.owners[owner]; c != nil {
		m.closeLocked(c)
	}
	if len(m.owners) >= 128 {
		return "", ErrBusy
	}
	c := &connection{owner: owner, lease: randomID(), runtimeKey: randomID(), model: model, seen: time.Now(), wake: make(chan struct{}, 1), requests: map[string]*pending{}}
	m.owners[owner], m.keys[c.runtimeKey] = c, c
	return c.lease, nil
}

func (m *Manager) Close(owner, lease string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.owners[owner]
	if c == nil {
		return nil
	}
	if lease != "" && c.lease != lease {
		return ErrStale
	}
	m.closeLocked(c)
	return nil
}

func (m *Manager) Model(owner string) (Model, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.owners[owner]
	if c == nil {
		return Model{}, false
	}
	if time.Since(c.seen) > heartbeatTTL {
		m.closeLocked(c)
		return Model{}, false
	}
	return c.model, true
}

func (m *Manager) Config(owner, runtimeURL string) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.owners[owner]
	if c == nil || time.Since(c.seen) > heartbeatTTL {
		if c != nil {
			m.closeLocked(c)
		}
		return nil, ErrOffline
	}
	return map[string]interface{}{
		"provider": "openai", "model": c.model.ID, "model_name": c.model.ID,
		"base_url": runtimeURL, "api_key": c.runtimeKey, "api_style": "/chat/completions",
		"max_tokens": c.model.MaxTokens, "context_window": c.model.ContextWindow,
		"omit_temperature": false, "temperature": 0.7, "auto_discover_models": false,
		"dsh_bridge": true, "reasoning_effort": c.model.ReasoningEffort,
		"profile_name":     "本机 DSH · " + c.model.Name,
		"failover_enabled": false, "failover_policy": map[string]interface{}{"enabled": false},
		"fallback_models": []string{}, "fallback_configs": []map[string]interface{}{},
	}, nil
}

func (m *Manager) Poll(ctx context.Context, owner, lease string, busy bool) (Poll, error) {
	m.mu.Lock()
	c := m.owners[owner]
	if c == nil || c.lease != lease || time.Since(c.seen) > heartbeatTTL {
		m.mu.Unlock()
		return Poll{}, ErrStale
	}
	if c.polling {
		m.mu.Unlock()
		return Poll{}, ErrBusy
	}
	c.polling = true
	c.seen = time.Now()
	m.mu.Unlock()
	defer func() { m.mu.Lock(); c.polling = false; m.mu.Unlock() }()
	wait := 20 * time.Second
	if busy {
		wait = time.Second
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	changed := false
	for {
		m.mu.Lock()
		if m.owners[owner] != c {
			m.mu.Unlock()
			return Poll{}, ErrStale
		}
		c.seen = time.Now()
		out := Poll{Active: make([]string, 0, len(c.requests))}
		var claimed *Request
		for _, id := range c.order {
			if p := c.requests[id]; p != nil {
				out.Active = append(out.Active, id)
				if p.claimed {
					v := p.request
					claimed = &v
				}
			}
		}
		if claimed != nil {
			out.Request = claimed
		} else {
			for _, id := range c.order {
				if p := c.requests[id]; p != nil {
					p.claimed = true
					v := p.request
					out.Request = &v
					break
				}
			}
		}
		m.mu.Unlock()
		if out.Request != nil || changed {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return Poll{}, ctx.Err()
		case <-deadline.C:
			return out, nil
		case <-c.wake:
			changed = true
		}
	}
}

func (m *Manager) Complete(owner, lease string, result Result) error {
	if len(result.Content) > MaxOutputBytes || len(result.Error) > 100 || result.InputTokens < 0 || result.OutputTokens < 0 || result.InputTokens > 10_000_000 || result.OutputTokens > 1_000_000 {
		return errors.New("invalid DSH result")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.owners[owner]
	if c == nil || c.lease != lease {
		return ErrStale
	}
	c.seen = time.Now()
	p := c.requests[result.ID]
	if p == nil || !p.claimed {
		return ErrStale
	}
	delete(c.requests, result.ID)
	p.result <- result
	notify(c)
	return nil
}

func (m *Manager) Call(ctx context.Context, key string, req Request) (Result, error) {
	if len(req.Messages) == 0 || len(req.Messages) > 4096 {
		return Result{}, errors.New("invalid model messages")
	}
	for _, v := range req.Messages {
		if v.Role != "system" && v.Role != "user" && v.Role != "assistant" {
			return Result{}, errors.New("unsupported model message role")
		}
	}
	raw, err := json.Marshal(req)
	if err != nil || len(raw) > MaxInputBytes || len(req.Stop) > 16 || len(req.ReasoningEffort) > 80 {
		return Result{}, errors.New("model request exceeds bridge limit")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	m.mu.Lock()
	c := m.keys[key]
	if c == nil || time.Since(c.seen) > heartbeatTTL {
		m.mu.Unlock()
		return Result{}, ErrOffline
	}
	if req.Model != c.model.ID {
		m.mu.Unlock()
		return Result{}, errors.New("DSH model selection changed; retry with the current model")
	}
	if len(c.requests) >= maxPending {
		m.mu.Unlock()
		return Result{}, ErrBusy
	}
	if req.MaxTokens <= 0 || req.MaxTokens > c.model.MaxTokens {
		req.MaxTokens = c.model.MaxTokens
	}
	req.ID = randomID()
	p := &pending{request: req, result: make(chan Result, 1)}
	c.requests[req.ID] = p
	// Compact on admission: cancelled and completed request IDs never accumulate.
	order := make([]string, 0, len(c.requests))
	for _, id := range c.order {
		if c.requests[id] != nil {
			order = append(order, id)
		}
	}
	c.order = append(order, req.ID)
	notify(c)
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(c.requests, req.ID); notify(c); m.mu.Unlock() }()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case result := <-p.result:
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}
			if result.Error != "" {
				return Result{}, fmt.Errorf("本机 DSH 模型调用失败 (%s)", result.Error)
			}
			if result.Content == "" {
				return Result{}, errors.New("本机 DSH 模型返回空内容")
			}
			return result, nil
		case <-ticker.C:
			m.mu.Lock()
			online := m.owners[c.owner] == c && time.Since(c.seen) <= heartbeatTTL
			m.mu.Unlock()
			if !online {
				return Result{}, ErrOffline
			}
		}
	}
}
