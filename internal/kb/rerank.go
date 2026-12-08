package kb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const DefaultRerankModel = "BAAI/bge-reranker-v2-m3"

// RerankResult represents one ranked document index and its relevance score.
type RerankResult struct {
	Index int
	Score float32
}

// TextReranker reranks candidate documents against a query.
type TextReranker interface {
	Rerank(ctx context.Context, query string, documents []string, topN int) ([]RerankResult, error)
}

// Reranker calls a SiliconFlow / Jina compatible /v1/rerank HTTP endpoint.
type Reranker struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

func NewReranker(baseURL, apiKey, modelName string, client *http.Client) (*Reranker, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid rerank base URL")
	}
	host := u.Hostname()
	loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return nil, errors.New("rerank base URL requires HTTPS outside loopback")
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n") {
		return nil, errors.New("invalid or missing rerank API key")
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		modelName = DefaultRerankModel
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	checked := *client
	checked.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &Reranker{
		endpoint: u.JoinPath("rerank").String(),
		apiKey:   apiKey,
		model:    modelName,
		client:   &checked,
	}, nil
}

func (r *Reranker) Rerank(ctx context.Context, query string, documents []string, topN int) ([]RerankResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, errors.New("rerank query must not be empty")
	}
	if len(documents) == 0 {
		return nil, nil
	}
	if topN <= 0 || topN > len(documents) {
		topN = len(documents)
	}
	payload := struct {
		Model           string   `json:"model"`
		Query           string   `json:"query"`
		Documents       []string `json:"documents"`
		TopN            int      `json:"top_n"`
		ReturnDocuments bool     `json:"return_documents"`
	}{
		Model:           r.model,
		Query:           q,
		Documents:       documents,
		TopN:            topN,
		ReturnDocuments: false,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not construct rerank request")
	}
	req.Header.Set("Authorization", "Bearer "+r.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("rerank request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rerank HTTP status %d", resp.StatusCode)
	}
	const maxRespBytes = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if err != nil || len(raw) > maxRespBytes {
		return nil, errors.New("could not read rerank response within size limit")
	}
	var decoded struct {
		Results []struct {
			Index          *int    `json:"index"`
			RelevanceScore float32 `json:"relevance_score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, errors.New("could not decode rerank response")
	}
	seen := make(map[int]bool, len(decoded.Results))
	out := make([]RerankResult, 0, len(decoded.Results))
	for _, entry := range decoded.Results {
		if entry.Index == nil || *entry.Index < 0 || *entry.Index >= len(documents) || seen[*entry.Index] {
			return nil, errors.New("rerank response has an invalid or duplicate index")
		}
		seen[*entry.Index] = true
		out = append(out, RerankResult{Index: *entry.Index, Score: entry.RelevanceScore})
	}
	slices.SortStableFunc(out, func(a, b RerankResult) int {
		return cmp.Compare(b.Score, a.Score)
	})
	if len(out) > topN {
		out = out[:topN]
	}
	return out, nil
}
