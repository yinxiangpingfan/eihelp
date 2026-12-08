package kb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbedderMatchesInputOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request method, path or headers: %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			Model    string   `json:"model"`
			Input    []string `json:"input"`
			Encoding string   `json:"encoding_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		} else if req.Model != "BAAI/bge-m3" || req.Encoding != "float" || len(req.Input) != 2 || req.Input[0] != "first" || req.Input[1] != "second" {
			t.Errorf("unexpected input: %#v", req)
		}
		one, two := make([]float32, 1024), make([]float32, 1024)
		one[0], two[0] = 1, 2
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{
			map[string]any{"index": 1, "embedding": two},
			map[string]any{"index": 0, "embedding": one},
		}})
	}))
	defer srv.Close()

	embed, err := NewEmbedder(srv.URL+"/v1/", "test-key", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	vectors, err := embed.Embed(t.Context(), []string{"first", "second"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vectors) != 2 || vectors[0][0] != 1 || vectors[1][0] != 2 {
		t.Fatal("vectors did not follow input order")
	}
}

func TestEmbedderRejectsInvalidResponses(t *testing.T) {
	for _, tt := range []struct {
		name string
		code int
		body string
		want string
	}{
		{"upstream failure does not expose body", 401, `secret detail`, "401"},
		{"wrong count", 200, `{"data":[]}`, "count"},
		{"wrong dimension", 200, `{"data":[{"index":0,"embedding":[0]}]}`, "dimension"},
		{"missing index", 200, `{"data":[{"embedding":[]}]}`, "index"},
		{"unknown index", 200, `{"data":[{"index":2,"embedding":[]}]}`, "index"},
		{"trailing junk", 200, `{"data":[]}garbage`, "decode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			embed, err := NewEmbedder(srv.URL+"/v1", "test-key", srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = embed.Embed(t.Context(), []string{"test"}); err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret detail") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestEmbedderRejectsInsecureConfiguration(t *testing.T) {
	for _, url := range []string{"http://example.com/v1", "not-a-url", "https://user:secret@example.com/v1"} {
		if _, err := NewEmbedder(url, "test-key", nil); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("invalid configuration error: %v", err)
		}
	}
	if _, err := NewEmbedder("https://example.com/v1", "", nil); err == nil {
		t.Fatal("expected missing API key error")
	}
}
