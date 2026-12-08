package kb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/milvus-io/milvus/client/v2/entity"
	"github.com/milvus-io/milvus/client/v2/index"
	"github.com/milvus-io/milvus/client/v2/milvusclient"
	"google.golang.org/grpc"
)

const (
	KnowledgeCollection = "knowledge"
	vectorField         = "dense"
	sparseField         = "sparse"
	textField           = "text"
	bm25FunctionName    = "text_bm25_emb"
	textMaxBytes        = 65535
	questionMaxBytes    = 65535
	answerMaxBytes      = 65535
	categoryMaxBytes    = 1020
	sectionPathMaxBytes = 2048
	contentTypeMaxBytes = 64
)

var ErrOutdatedMilvusSchema = errors.New("Milvus knowledge 集合缺少 ch04 所需的 BM25/元数据字段，请执行 make kb-rebuild 重建集合并同步数据")

type VectorRow struct {
	ID          int64
	Vector      []float32
	Text        string
	Question    string
	Answer      string
	Category    string
	SectionPath string
	ContentType string
}

type VectorHit struct {
	ID          int64   `json:"id"`
	Score       float32 `json:"score"`
	RerankScore float32 `json:"rerank_score,omitempty"`
	Question    string  `json:"question"`
	Answer      string  `json:"answer"`
	Category    string  `json:"category"`
	SectionPath string  `json:"section_path"`
	ContentType string  `json:"content_type"`
}

type Milvus struct {
	client     *milvusclient.Client
	collection string
}

var knowledgeOutputFields = []string{"question", "answer", "category", "section_path", "content_type"}

func NewMilvus(ctx context.Context, address, collection string) (*Milvus, error) {
	if strings.TrimSpace(address) == "" || strings.TrimSpace(collection) == "" {
		return nil, fmt.Errorf("Milvus address and collection are required")
	}
	// A shared, nonblocking connection lets the customer service start even
	// when Milvus is down. The individual RPC context bounds each request.
	client, err := milvusclient.New(ctx, &milvusclient.ClientConfig{
		Address:     address,
		DisableConn: true,
		DialOptions: []grpc.DialOption{grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(16 << 20))},
	})
	if err != nil {
		return nil, fmt.Errorf("connect to Milvus: %w", err)
	}
	return &Milvus{client: client, collection: collection}, nil
}

func (m *Milvus) Close(ctx context.Context) error { return m.client.Close(ctx) }

// DeleteByIDs 按主键批量删除 Milvus 向量(用于审核通过发布半失败时的幽灵向量回滚)。
func (m *Milvus) DeleteByIDs(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := m.client.Delete(ctx, milvusclient.NewDeleteOption(m.collection).WithInt64IDs("id", ids)); err != nil {
		return fmt.Errorf("delete Milvus ids %v: %w", ids, err)
	}
	return nil
}

func knowledgeSchema(collection string) *entity.Schema {
	return entity.NewSchema().WithName(collection).
		WithField(entity.NewField().WithName("id").WithDataType(entity.FieldTypeInt64).WithIsPrimaryKey(true).WithIsAutoID(false)).
		WithField(entity.NewField().WithName(vectorField).WithDataType(entity.FieldTypeFloatVector).WithDim(EmbeddingDimension)).
		WithField(entity.NewField().WithName(textField).WithDataType(entity.FieldTypeVarChar).WithMaxLength(textMaxBytes).WithEnableAnalyzer(true).WithAnalyzerParams(map[string]any{"type": "chinese"})).
		WithField(entity.NewField().WithName(sparseField).WithDataType(entity.FieldTypeSparseVector)).
		WithField(entity.NewField().WithName("question").WithDataType(entity.FieldTypeVarChar).WithMaxLength(questionMaxBytes)).
		WithField(entity.NewField().WithName("answer").WithDataType(entity.FieldTypeVarChar).WithMaxLength(answerMaxBytes)).
		WithField(entity.NewField().WithName("category").WithDataType(entity.FieldTypeVarChar).WithMaxLength(categoryMaxBytes)).
		WithField(entity.NewField().WithName("section_path").WithDataType(entity.FieldTypeVarChar).WithMaxLength(sectionPathMaxBytes)).
		WithField(entity.NewField().WithName("content_type").WithDataType(entity.FieldTypeVarChar).WithMaxLength(contentTypeMaxBytes)).
		WithFunction(entity.NewFunction().
			WithName(bm25FunctionName).
			WithType(entity.FunctionTypeBM25).
			WithInputFields(textField).
			WithOutputFields(sparseField))
}

// EnsureCollection creates the ch04 schema when absent, or verifies an existing
// collection has all required BM25 and metadata fields without dropping data.
func (m *Milvus) EnsureCollection(ctx context.Context) error {
	present, err := m.client.HasCollection(ctx, milvusclient.NewHasCollectionOption(m.collection))
	if err != nil {
		return fmt.Errorf("check Milvus collection: %w", err)
	}
	if !present {
		if err := m.client.CreateCollection(ctx, milvusclient.NewCreateCollectionOption(m.collection, knowledgeSchema(m.collection))); err != nil {
			return fmt.Errorf("create Milvus collection: %w", err)
		}
	} else {
		coll, err := m.client.DescribeCollection(ctx, milvusclient.NewDescribeCollectionOption(m.collection))
		if err != nil {
			return fmt.Errorf("describe Milvus collection: %w", err)
		}
		if !hasCh04Schema(coll.Schema) {
			return ErrOutdatedMilvusSchema
		}
	}
	return m.ensureIndexesAndLoad(ctx)
}

// RebuildCollection explicitly drops an existing collection and recreates it
// with the ch04 BM25 + metadata schema.
func (m *Milvus) RebuildCollection(ctx context.Context) error {
	present, err := m.client.HasCollection(ctx, milvusclient.NewHasCollectionOption(m.collection))
	if err != nil {
		return fmt.Errorf("check Milvus collection: %w", err)
	}
	if present {
		if err := m.client.DropCollection(ctx, milvusclient.NewDropCollectionOption(m.collection)); err != nil {
			return fmt.Errorf("drop Milvus collection: %w", err)
		}
	}
	if err := m.client.CreateCollection(ctx, milvusclient.NewCreateCollectionOption(m.collection, knowledgeSchema(m.collection))); err != nil {
		return fmt.Errorf("create Milvus collection: %w", err)
	}
	return m.ensureIndexesAndLoad(ctx)
}

func hasCh04Schema(s *entity.Schema) bool {
	if s == nil {
		return false
	}
	fields := make(map[string]bool, len(s.Fields))
	for _, f := range s.Fields {
		fields[f.Name] = true
	}
	for _, req := range []string{"id", vectorField, textField, sparseField, "question", "answer", "category", "section_path", "content_type"} {
		if !fields[req] {
			return false
		}
	}
	for _, fn := range s.Functions {
		if fn.Type == entity.FunctionTypeBM25 {
			return true
		}
	}
	return false
}

func (m *Milvus) ensureIndexesAndLoad(ctx context.Context) error {
	denseTask, err := m.client.CreateIndex(ctx, milvusclient.NewCreateIndexOption(m.collection, vectorField, index.NewAutoIndex(entity.COSINE)))
	if err != nil {
		return fmt.Errorf("create Milvus COSINE index: %w", err)
	}
	if err := denseTask.Await(ctx); err != nil {
		return fmt.Errorf("await Milvus COSINE index: %w", err)
	}
	sparseTask, err := m.client.CreateIndex(ctx, milvusclient.NewCreateIndexOption(m.collection, sparseField, index.NewAutoIndex(entity.BM25)))
	if err != nil {
		return fmt.Errorf("create Milvus BM25 index: %w", err)
	}
	if err := sparseTask.Await(ctx); err != nil {
		return fmt.Errorf("await Milvus BM25 index: %w", err)
	}
	load, err := m.client.LoadCollection(ctx, milvusclient.NewLoadCollectionOption(m.collection))
	if err != nil {
		return fmt.Errorf("load Milvus collection: %w", err)
	}
	if err := load.Await(ctx); err != nil {
		return fmt.Errorf("await Milvus collection load: %w", err)
	}
	return nil
}

func (m *Milvus) Upsert(ctx context.Context, rows []VectorRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(rows))
	vectors := make([][]float32, 0, len(rows))
	texts := make([]string, 0, len(rows))
	questions := make([]string, 0, len(rows))
	answers := make([]string, 0, len(rows))
	categories := make([]string, 0, len(rows))
	sectionPaths := make([]string, 0, len(rows))
	contentTypes := make([]string, 0, len(rows))
	wanted := make(map[int64]bool, len(rows))
	for _, row := range rows {
		if row.ID <= 0 || wanted[row.ID] || len(row.Vector) != EmbeddingDimension {
			return fmt.Errorf("invalid Milvus row for chunk %d", row.ID)
		}
		textVal := row.Text
		if textVal == "" {
			textVal = row.Category + "\n" + row.Question + "\n" + row.Answer
		}
		if len(textVal) > textMaxBytes || len(row.Question) > questionMaxBytes || len(row.Answer) > answerMaxBytes ||
			len(row.Category) > categoryMaxBytes || len(row.SectionPath) > sectionPathMaxBytes || len(row.ContentType) > contentTypeMaxBytes {
			return fmt.Errorf("Milvus text field too long for chunk %d", row.ID)
		}
		ids = append(ids, row.ID)
		vectors = append(vectors, row.Vector)
		texts = append(texts, textVal)
		questions = append(questions, row.Question)
		answers = append(answers, row.Answer)
		categories = append(categories, row.Category)
		sectionPaths = append(sectionPaths, row.SectionPath)
		contentTypes = append(contentTypes, row.ContentType)
		wanted[row.ID] = true
	}
	result, err := m.client.Upsert(ctx, milvusclient.NewColumnBasedInsertOption(m.collection).
		WithInt64Column("id", ids).
		WithFloatVectorColumn(vectorField, EmbeddingDimension, vectors).
		WithVarcharColumn(textField, texts).
		WithVarcharColumn("question", questions).
		WithVarcharColumn("answer", answers).
		WithVarcharColumn("category", categories).
		WithVarcharColumn("section_path", sectionPaths).
		WithVarcharColumn("content_type", contentTypes))
	if err != nil {
		return fmt.Errorf("upsert Milvus rows: %w", err)
	}
	if result.UpsertCount != int64(len(ids)) || result.IDs == nil || result.IDs.Len() != len(ids) {
		return fmt.Errorf("Milvus did not confirm every upserted row")
	}
	for i := range ids {
		id, err := result.IDs.GetAsInt64(i)
		if err != nil || !wanted[id] {
			return fmt.Errorf("Milvus returned an unexpected upsert ID")
		}
		delete(wanted, id)
	}
	return nil
}

func (m *Milvus) Flush(ctx context.Context) error {
	task, err := m.client.Flush(ctx, milvusclient.NewFlushOption(m.collection))
	if err != nil {
		return fmt.Errorf("flush Milvus collection: %w", err)
	}
	if err := task.Await(ctx); err != nil {
		return fmt.Errorf("await Milvus flush: %w", err)
	}
	return nil
}

// Search preserves ch03 compatibility by running an unfiltered dense COSINE search.
func (m *Milvus) Search(ctx context.Context, vector []float32, topK int) ([]VectorHit, error) {
	return m.DenseSearch(ctx, vector, topK, "")
}

func (m *Milvus) DenseSearch(ctx context.Context, vector []float32, topK int, category string) ([]VectorHit, error) {
	if len(vector) != EmbeddingDimension || topK < 1 {
		return nil, fmt.Errorf("invalid Milvus dense search dimension or limit")
	}
	opt := milvusclient.NewSearchOption(m.collection, topK, []entity.Vector{entity.FloatVector(vector)}).
		WithANNSField(vectorField).
		WithConsistencyLevel(entity.ClStrong).
		WithOutputFields(knowledgeOutputFields...)
	if cat := strings.TrimSpace(category); cat != "" {
		opt = opt.WithFilter("category == {cat}").WithTemplateParam("cat", cat)
	}
	sets, err := m.client.Search(ctx, opt)
	if err != nil {
		return nil, fmt.Errorf("dense search Milvus: %w", err)
	}
	return parseResultSets(sets)
}

func (m *Milvus) BM25Search(ctx context.Context, text string, topK int, category string) ([]VectorHit, error) {
	if topK < 1 {
		return nil, fmt.Errorf("invalid Milvus BM25 search limit")
	}
	q := strings.TrimSpace(text)
	if q == "" {
		return nil, nil
	}
	opt := milvusclient.NewSearchOption(m.collection, topK, []entity.Vector{entity.Text(q)}).
		WithANNSField(sparseField).
		WithSearchParam("metric_type", string(entity.BM25)).
		WithConsistencyLevel(entity.ClStrong).
		WithOutputFields(knowledgeOutputFields...)
	if cat := strings.TrimSpace(category); cat != "" {
		opt = opt.WithFilter("category == {cat}").WithTemplateParam("cat", cat)
	}
	sets, err := m.client.Search(ctx, opt)
	if err != nil {
		return nil, fmt.Errorf("bm25 search Milvus: %w", err)
	}
	return parseResultSets(sets)
}

func (m *Milvus) HybridSearch(ctx context.Context, vector []float32, bm25Text string, topK, recallTopK int, category string) ([]VectorHit, error) {
	if len(vector) != EmbeddingDimension || topK < 1 || recallTopK < 1 {
		return nil, fmt.Errorf("invalid Milvus hybrid search parameters")
	}
	q := strings.TrimSpace(bm25Text)
	if q == "" {
		return m.DenseSearch(ctx, vector, topK, category)
	}
	denseReq := milvusclient.NewAnnRequest(vectorField, recallTopK, entity.FloatVector(vector)).
		WithSearchParam("metric_type", string(entity.COSINE))
	sparseReq := milvusclient.NewAnnRequest(sparseField, recallTopK, entity.Text(q)).
		WithSearchParam("metric_type", string(entity.BM25))
	if cat := strings.TrimSpace(category); cat != "" {
		denseReq = denseReq.WithFilter("category == {cat}").WithTemplateParam("cat", cat)
		sparseReq = sparseReq.WithFilter("category == {cat}").WithTemplateParam("cat", cat)
	}
	opt := milvusclient.NewHybridSearchOption(m.collection, topK, denseReq, sparseReq).
		WithReranker(milvusclient.NewRRFReranker()).
		WithConsistencyLevel(entity.ClStrong).
		WithOutputFields(knowledgeOutputFields...)
	sets, err := m.client.HybridSearch(ctx, opt)
	if err != nil {
		return nil, fmt.Errorf("hybrid search Milvus: %w", err)
	}
	return parseResultSets(sets)
}

func parseResultSets(sets []milvusclient.ResultSet) ([]VectorHit, error) {
	if len(sets) != 1 {
		return nil, fmt.Errorf("unexpected number of Milvus result sets: %d", len(sets))
	}
	s := sets[0]
	if s.Err != nil {
		return nil, fmt.Errorf("Milvus result set: %w", s.Err)
	}
	if s.Len() == 0 {
		return nil, nil
	}
	questions := s.GetColumn("question")
	answers := s.GetColumn("answer")
	categories := s.GetColumn("category")
	sectionPaths := s.GetColumn("section_path")
	contentTypes := s.GetColumn("content_type")
	if s.IDs == nil || questions == nil || answers == nil || categories == nil ||
		len(s.Scores) != s.Len() || s.IDs.Len() != s.Len() ||
		questions.Len() != s.Len() || answers.Len() != s.Len() || categories.Len() != s.Len() {
		return nil, fmt.Errorf("incomplete Milvus search result")
	}
	hits := make([]VectorHit, 0, s.Len())
	for i, score := range s.Scores {
		id, idErr := s.IDs.GetAsInt64(i)
		q, qErr := questions.GetAsString(i)
		a, aErr := answers.GetAsString(i)
		c, cErr := categories.GetAsString(i)
		if idErr != nil || qErr != nil || aErr != nil || cErr != nil {
			return nil, fmt.Errorf("invalid Milvus search result at position %d", i)
		}
		var sp, ct string
		if sectionPaths != nil && sectionPaths.Len() == s.Len() {
			sp, _ = sectionPaths.GetAsString(i)
		}
		if contentTypes != nil && contentTypes.Len() == s.Len() {
			ct, _ = contentTypes.GetAsString(i)
		}
		hits = append(hits, VectorHit{
			ID:          id,
			Score:       score,
			Question:    q,
			Answer:      a,
			Category:    c,
			SectionPath: sp,
			ContentType: ct,
		})
	}
	return hits, nil
}
