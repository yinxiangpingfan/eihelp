package kb

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/milvus-io/milvus/client/v2/entity"
)

func TestHasCh04Schema(t *testing.T) {
	if !hasCh04Schema(knowledgeSchema(KnowledgeCollection)) {
		t.Fatal("ch04 knowledgeSchema must pass hasCh04Schema")
	}
	legacy := entity.NewSchema().WithName(KnowledgeCollection).
		WithField(entity.NewField().WithName("id").WithDataType(entity.FieldTypeInt64).WithIsPrimaryKey(true)).
		WithField(entity.NewField().WithName("dense").WithDataType(entity.FieldTypeFloatVector).WithDim(EmbeddingDimension)).
		WithField(entity.NewField().WithName("question").WithDataType(entity.FieldTypeVarChar).WithMaxLength(65535)).
		WithField(entity.NewField().WithName("answer").WithDataType(entity.FieldTypeVarChar).WithMaxLength(65535)).
		WithField(entity.NewField().WithName("category").WithDataType(entity.FieldTypeVarChar).WithMaxLength(1020))
	if hasCh04Schema(legacy) {
		t.Fatal("legacy ch03 schema must fail hasCh04Schema")
	}
}

func TestNewMilvusDoesNotWaitForServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// The socket accepts TCP connections but never provides a gRPC service.
	startup, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	client, err := NewMilvus(startup, listener.Addr().String(), "knowledge")
	if err != nil {
		t.Fatalf("client creation must not require a healthy server: %v", err)
	}
	defer client.Close(context.Background())
	query, stop := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer stop()
	if _, err := client.Search(query, make([]float32, EmbeddingDimension), 1); err == nil {
		t.Fatal("expected search to fail when the server does not respond")
	}
}
