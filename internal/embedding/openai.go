package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	defaultOpenAIURL   = "https://api.openai.com/v1/embeddings"
	defaultOpenAIModel = "text-embedding-3-small"
)

var openAIRetryBaseDelay = 500 * time.Millisecond

// OpenAIProvider implements Provider for OpenAI-compatible embedding APIs.
type OpenAIProvider struct {
	apiKey    string
	model     string
	baseURL   string
	client    *http.Client
	dimension atomic.Int64
}

func NewOpenAIProvider(apiKey, model string) *OpenAIProvider {
	return NewOpenAIProviderWithURL(apiKey, model, "")
}

func NewOpenAIProviderWithURL(apiKey, model, baseURL string) *OpenAIProvider {
	if model == "" {
		model = defaultOpenAIModel
	}
	if baseURL == "" {
		baseURL = defaultOpenAIURL
	}
	p := &OpenAIProvider{
		apiKey: apiKey, model: model, baseURL: baseURL,
		client: &http.Client{Timeout: 30 * time.Second},
	}
	p.dimension.Store(int64(knownDimension(model)))
	return p
}

func (p *OpenAIProvider) Model() string   { return p.model }
func (p *OpenAIProvider) Dimensions() int { return int(p.dimension.Load()) }

func (p *OpenAIProvider) Embed(ctx context.Context, input string) ([]float32, error) {
	resp, err := p.postJSONWithRetry(ctx, map[string]any{"input": input, "model": p.model})
	if err != nil {
		return nil, fmt.Errorf("openai request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeOpenAIError(resp)
	}
	var result struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("openai decode: %w", err)
	}
	if len(result.Data) == 0 || len(result.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("openai: empty response")
	}
	p.dimension.Store(int64(len(result.Data[0].Embedding)))
	return result.Data[0].Embedding, nil
}

func (p *OpenAIProvider) EmbedBatch(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	resp, err := p.postJSONWithRetry(ctx, map[string]any{"input": inputs, "model": p.model})
	if err != nil {
		return nil, fmt.Errorf("openai batch request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeOpenAIError(resp)
	}
	var result struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("openai decode: %w", err)
	}
	if len(result.Data) != len(inputs) {
		return nil, fmt.Errorf("openai: expected %d embeddings, got %d", len(inputs), len(result.Data))
	}
	vectors := make([][]float32, len(inputs))
	for _, item := range result.Data {
		if item.Index < 0 || item.Index >= len(vectors) || len(item.Embedding) == 0 {
			return nil, fmt.Errorf("openai: invalid embedding index %d", item.Index)
		}
		vectors[item.Index] = item.Embedding
		p.dimension.Store(int64(len(item.Embedding)))
	}
	for i, vector := range vectors {
		if len(vector) == 0 {
			return nil, fmt.Errorf("openai: missing embedding at index %d", i)
		}
	}
	return vectors, nil
}

func (p *OpenAIProvider) postJSONWithRetry(ctx context.Context, payload any) (*http.Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var lastResp *http.Response
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := p.client.Do(req)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastResp, lastErr = nil, err
			if attempt < 3 {
				if err := waitOpenAIRetry(ctx, openAIRetryDelay(attempt, nil)); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !shouldRetryOpenAI(resp.StatusCode) {
			return resp, nil
		}
		lastResp, lastErr = resp, nil
		if attempt == 3 {
			break
		}
		delay := openAIRetryDelay(attempt, resp)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err := waitOpenAIRetry(ctx, delay); err != nil {
			return nil, err
		}
	}
	if lastResp != nil {
		return lastResp, nil
	}
	return nil, lastErr
}

func decodeOpenAIError(resp *http.Response) error {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return fmt.Errorf("openai API %d: %s", resp.StatusCode, body.Error.Message)
}

func shouldRetryOpenAI(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func waitOpenAIRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func openAIRetryDelay(attempt int, resp *http.Response) time.Duration {
	delay := openAIRetryBaseDelay * time.Duration(1<<attempt)
	if resp == nil {
		return delay
	}
	seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil {
		return delay
	}
	if headerDelay := time.Duration(seconds) * time.Second; headerDelay > delay {
		return headerDelay
	}
	return delay
}

func knownDimension(model string) int {
	switch model {
	case "text-embedding-3-large":
		return 3072
	case "text-embedding-3-small", "text-embedding-ada-002":
		return 1536
	default:
		return 0
	}
}
