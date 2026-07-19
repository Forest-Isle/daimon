package embedding

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func mockOllama(t *testing.T, hasModel bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, _ *http.Request) {
		var models []map[string]string
		if hasModel {
			models = []map[string]string{{"name": "nomic-embed-text:latest"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
	})
	mux.HandleFunc("/api/pull", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"status\":\"success\"}\n"))
	})
	mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": []float32{0.1, 0.2, 0.3}}},
		})
	})
	return httptest.NewServer(mux)
}

func localWaitContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestLocalProviderReadyAndVersioned(t *testing.T) {
	server := mockOllama(t, true)
	defer server.Close()
	provider, wait := StartLocal(LocalOptions{Host: server.URL, Model: "nomic-embed-text"})
	ctx := localWaitContext(t)
	if !wait(ctx) {
		t.Fatal("provider did not become ready")
	}
	vector, err := provider.Embed(ctx, "hello")
	if err != nil || len(vector) != 3 || provider.Model() != "nomic-embed-text" || provider.Dimensions() != 3 {
		t.Fatalf("vector=%v err=%v model=%s dim=%d", vector, err, provider.Model(), provider.Dimensions())
	}
}

func TestLocalProviderMissingModelStaysDisabledWithoutPull(t *testing.T) {
	server := mockOllama(t, false)
	defer server.Close()
	provider, wait := StartLocal(LocalOptions{Host: server.URL, AutoPull: false})
	ctx := localWaitContext(t)
	if wait(ctx) {
		t.Fatal("missing model unexpectedly became ready")
	}
	vector, err := provider.Embed(ctx, "hello")
	if err != nil || vector != nil {
		t.Fatalf("vector=%v err=%v", vector, err)
	}
}
