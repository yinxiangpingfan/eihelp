package kb

import (
	"errors"
	"os"
	"testing"

	"github.com/joho/godotenv"
)

func TestEmbedderLive(t *testing.T) {
	if os.Getenv("EIHELP_LIVE_EMBED") != "1" {
		t.Skip("live smoke; run make kb-embed-smoke")
	}
	env, err := godotenv.Read("../../.env")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal("could not read project .env")
	}
	get := func(name string) string {
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		return env[name]
	}
	baseURL := get("EMBED_BASE_URL")
	if baseURL == "" {
		baseURL = "https://api.siliconflow.cn/v1"
	}
	embed, err := NewEmbedder(baseURL, get("EMBED_API_KEY"), nil)
	if err != nil {
		t.Fatal(err)
	}
	vectors, err := embed.Embed(t.Context(), []string{"邮费是多少", "运费与包邮"})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d vectors, %d dimensions each", EmbeddingModel, len(vectors), len(vectors[0]))
}
