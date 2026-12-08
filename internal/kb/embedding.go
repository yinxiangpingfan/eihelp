package kb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	EmbeddingModel     = "BAAI/bge-m3"
	EmbeddingDimension = 1024
	maxEmbedBatch      = 32
)

// Embedder calls a BGE-M3 OpenAI-compatible embedding endpoint.
type Embedder struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func NewEmbedder(baseURL, apiKey string, client *http.Client) (*Embedder, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid embedding base URL")
	}
	host := u.Hostname()
	loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("embedding base URL requires HTTPS outside loopback")
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n") {
		return nil, errors.New("invalid or missing embedding API key")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	checked := *client
	checked.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &Embedder{endpoint: u.JoinPath("embeddings").String(), apiKey: apiKey, client: &checked}, nil
}

func (e *Embedder) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if len(inputs) == 0 || len(inputs) > maxEmbedBatch {
		return nil, fmt.Errorf("embedding batch must have 1 to %d inputs", maxEmbedBatch)
	}
	for i, input := range inputs {
		if strings.TrimSpace(input) == "" {
			return nil, fmt.Errorf("empty embedding input at index %d", i)
		}
	}
	payload := struct {
		Model    string   `json:"model"`
		Input    []string `json:"input"`
		Encoding string   `json:"encoding_format"`
	}{Model: EmbeddingModel, Input: inputs, Encoding: "float"}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not construct embedding request")
	}
	req.Header.Set("Authorization", "Bearer "+e.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("embedding request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embedding HTTP status %d", resp.StatusCode)
	}
	limit := int64(len(inputs)*32*1024 + 16*1024)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("could not read embedding response within size limit")
	}
	var result struct {
		Data []struct {
			Index     *int      `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, errors.New("could not decode embedding response")
	}
	if len(result.Data) != len(inputs) {
		return nil, errors.New("embedding response count does not match request")
	}
	out := make([][]float32, len(inputs))
	for _, entry := range result.Data {
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= len(out) || out[*entry.Index] != nil {
			return nil, errors.New("embedding response has an invalid or repeated index")
		}
		if len(entry.Embedding) != EmbeddingDimension {
			return nil, fmt.Errorf("embedding dimension %d; expected %d", len(entry.Embedding), EmbeddingDimension)
		}
		out[*entry.Index] = entry.Embedding
	}
	return out, nil
}
