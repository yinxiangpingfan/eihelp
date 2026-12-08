package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKBConfigPrecedenceAndRedaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("EMBED_API_KEY=file-value\nMILVUS_ADDRESS=file-address\nMYSQL_DSN=file-dsn\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EMBED_API_KEY", "process-value")
	t.Setenv("MILVUS_ADDRESS", "")
	t.Setenv("MYSQL_DSN", "")
	cfg, err := loadKBConfig(path)
	if err != nil || cfg.embedKey != "process-value" || cfg.milvusAddress != "file-address" || cfg.mysqlDSN != "file-dsn" {
		t.Fatal("environment should take precedence without requiring chat configuration")
	}
	if err := os.WriteFile(path, []byte("'unterminated-secret-line"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadKBConfig(path); err == nil || strings.Contains(err.Error(), "unterminated-secret-line") {
		t.Fatal("malformed dotenv error should redact file contents")
	}
}

func TestKBFaultsNotPublicFlags(t *testing.T) {
	if err := run(t.Context(), []string{"import", "-fault=after-upsert"}, io.Discard); err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
		t.Fatalf("unexpected result: %v", err)
	}
}
