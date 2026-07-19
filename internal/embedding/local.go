package embedding

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultLocalEngine = "ollama"
	defaultLocalModel  = "nomic-embed-text"
	defaultLocalHost   = "http://localhost:11434"
)

type LocalOptions struct {
	Engine   string
	Model    string
	Host     string
	AutoPull bool
}

type lazyProvider struct {
	delegate atomic.Pointer[Provider]
	ready    chan struct{}
	ok       atomic.Bool
	model    string
}

func (p *lazyProvider) Embed(ctx context.Context, input string) ([]float32, error) {
	if delegate := p.delegate.Load(); delegate != nil {
		return (*delegate).Embed(ctx, input)
	}
	return nil, nil
}

func (p *lazyProvider) EmbedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	if delegate := p.delegate.Load(); delegate != nil {
		return (*delegate).EmbedBatch(ctx, inputs)
	}
	return make([][]float32, len(inputs)), nil
}

func (p *lazyProvider) Model() string { return p.model }

func (p *lazyProvider) Dimensions() int {
	if delegate := p.delegate.Load(); delegate != nil {
		return (*delegate).Dimensions()
	}
	return 0
}

func (p *lazyProvider) waitReady(ctx context.Context) bool {
	select {
	case <-p.ready:
		return p.ok.Load()
	case <-ctx.Done():
		return false
	}
}

func (p *lazyProvider) set(delegate Provider) {
	p.delegate.Store(&delegate)
	p.ok.Store(true)
}

// StartLocal starts non-blocking Ollama discovery and optional model pull.
func StartLocal(options LocalOptions) (Provider, func(context.Context) bool) {
	if options.Engine == "" {
		options.Engine = defaultLocalEngine
	}
	if options.Model == "" {
		options.Model = defaultLocalModel
	}
	if options.Host == "" {
		options.Host = defaultLocalHost
	}
	p := &lazyProvider{ready: make(chan struct{}), model: options.Model}
	go p.warmup(options)
	return p, p.waitReady
}

func (p *lazyProvider) warmup(options LocalOptions) {
	defer close(p.ready)
	if options.Engine != defaultLocalEngine {
		slog.Warn("local embedding: unsupported engine, staying disabled", "engine", options.Engine)
		return
	}
	host := strings.TrimRight(options.Host, "/")
	present, err := ollamaHasModel(host, options.Model)
	if err != nil {
		slog.Warn("local embedding: daemon unavailable", "host", host, "err", err)
		return
	}
	if !present {
		if !options.AutoPull {
			slog.Warn("local embedding: model missing and auto_pull disabled", "model", options.Model)
			return
		}
		if err := ollamaPull(host, options.Model); err != nil {
			slog.Warn("local embedding: pull failed", "model", options.Model, "err", err)
			return
		}
	}
	provider := NewCachedProvider(NewOpenAIProviderWithURL("ollama", options.Model, host+"/v1/embeddings"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vector, err := provider.Embed(ctx, "ok")
	if err != nil || len(vector) == 0 {
		slog.Warn("local embedding: verification failed", "err", err)
		return
	}
	p.set(provider)
	slog.Info("local embedding ready", "engine", options.Engine, "model", options.Model, "dim", len(vector))
}

func ollamaHasModel(host, model string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/api/tags", nil)
	if err != nil {
		return false, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("ollama tags: status %d", resp.StatusCode)
	}
	var body struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, err
	}
	for _, candidate := range body.Models {
		if candidate.Name == model || strings.HasPrefix(candidate.Name, model+":") {
			return true, nil
		}
	}
	return false, nil
}

func ollamaPull(host, model string) error {
	payload, _ := json.Marshal(map[string]string{"name": model})
	req, err := http.NewRequest(http.MethodPost, host+"/api/pull", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ollama pull: status %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var message struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(line, &message) == nil && message.Error != "" {
			return fmt.Errorf("ollama pull: %s", message.Error)
		}
	}
	return scanner.Err()
}
