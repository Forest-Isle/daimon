package embedding

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAIProviderRetriesAndLearnsDimension(t *testing.T) {
	oldDelay := openAIRetryBaseDelay
	openAIRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { openAIRetryBaseDelay = oldDelay })
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"limited"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[-0.1,0.2]}]}`))
	}))
	defer server.Close()
	provider := NewOpenAIProviderWithURL("key", "custom-model", server.URL)
	vector, err := provider.Embed(context.Background(), "hello")
	if err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 || len(vector) != 2 || provider.Dimensions() != 2 || provider.Model() != "custom-model" {
		t.Fatalf("hits=%d vector=%v model=%s dim=%d", hits.Load(), vector, provider.Model(), provider.Dimensions())
	}
}

func TestOpenAIProviderReturnsFinal5xx(t *testing.T) {
	oldDelay := openAIRetryBaseDelay
	openAIRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { openAIRetryBaseDelay = oldDelay })
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"unavailable"}}`))
	}))
	defer server.Close()
	_, err := NewOpenAIProviderWithURL("key", "model", server.URL).Embed(context.Background(), "hello")
	if err == nil || hits.Load() != 4 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
}
