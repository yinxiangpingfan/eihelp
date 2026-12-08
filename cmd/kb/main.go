package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/store"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const kbUsage = "usage: kb {schema|rebuild|import|resume|mine|review|search|eval|cost-report|calibrate-confidence|flywheel|eval-flywheel} [-env .env]"

type kbConfig struct {
	mysqlDSN       string
	embedURL       string
	embedKey       string
	rerankURL      string
	rerankKey      string
	rerankModel    string
	recallTopK     int
	rerankTopK     int
	rerankMinScore float32
	faqMinScore    float32
	subquerySplit  bool
	milvusAddress  string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	return runWithHooks(ctx, args, out, importHooks{})
}

// Only the Go integration test injects these hooks and a non-production collection.
// Neither environment variables nor flags can configure them in the CLI binary.
type importHooks struct {
	collection   string
	afterPersist func() error
	afterUpsert  func() error
}

func runWithHooks(ctx context.Context, args []string, out io.Writer, hooks importHooks) error {
	if len(args) == 0 {
		return errors.New(kbUsage)
	}
	cmd := args[0]
	switch cmd {
	case "-h", "--help", "help":
		fmt.Fprintln(out, kbUsage)
		return nil
	case "mine":
		return runMining(ctx, args[1:], out)
	case "review":
		return runReview(ctx, args[1:], out)
	case "search":
		return runSearch(ctx, args[1:], out)
	case "eval":
		return runEval(ctx, args[1:], out)
	case "cost-report":
		return runCostReport(ctx, args[1:], out)
	case "calibrate-confidence":
		return runCalibrateConfidence(ctx, args[1:], out)
	case "flywheel":
		return runFlywheel(ctx, args[1:], out)
	case "eval-flywheel":
		return runEvalFlywheel(ctx, args[1:], out)
	case "init":
		cmd = "schema"
	case "schema", "rebuild", "import", "resume":
	default:
		return errors.New(kbUsage)
	}
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	envPath := flags.String("env", ".env", "read configuration from this environment file")
	var dir string
	if cmd == "import" {
		flags.StringVar(&dir, "dir", "data/kb", "document directory")
	}
	if err := flags.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(out, kbUsage)
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return errors.New(kbUsage)
	}
	cfg, err := loadKBConfig(*envPath)
	if err != nil {
		return err
	}
	collection := kb.KnowledgeCollection
	if hooks.collection != "" {
		collection = hooks.collection
	}
	if cmd == "schema" {
		milvus, err := openKnowledgeIndex(ctx, cfg, collection)
		if err != nil {
			return err
		}
		defer milvus.Close(context.Background())
		if err := milvus.EnsureCollection(ctx); err != nil {
			return err
		}
		fmt.Fprintln(out, "knowledge collection ready")
		return nil
	}

	embedder, err := kb.NewEmbedder(cfg.embedURL, cfg.embedKey, nil)
	if err != nil {
		return fmt.Errorf("configure knowledge embedder (EMBED_BASE_URL, EMBED_API_KEY): %w", err)
	}
	var docs [][]store.KnowledgeChunk
	if cmd == "import" {
		docs, err = kb.LoadDocuments(dir)
		if err != nil {
			return err
		}
	}
	db, err := openKnowledgeDB(ctx, cfg.mysqlDSN)
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return errors.New("could not access MySQL connection pool")
	}
	defer sqlDB.Close()
	repo := store.NewRepo(db)
	if cmd == "import" {
		added, err := repo.AddDocuments(ctx, docs)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "persisted %d new knowledge chunks\n", added)
		if hooks.afterPersist != nil {
			if err := hooks.afterPersist(); err != nil {
				return fmt.Errorf("after document persistence: %w", err)
			}
		}
	}

	milvus, err := openKnowledgeIndex(ctx, cfg, collection)
	if err != nil {
		return err
	}
	defer milvus.Close(context.Background())
	publisher := kb.Publisher{Repo: repo, Embedder: embedder, Index: milvus, AfterUpsert: hooks.afterUpsert}
	if cmd == "rebuild" {
		if err := milvus.RebuildCollection(ctx); err != nil {
			return err
		}
		rebuilt, err := publisher.RepublishAll(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "rebuilt Milvus collection and synced %d published knowledge chunks\n", rebuilt)
	}
	published, err := publisher.Resume(ctx, nil)
	fmt.Fprintf(out, "published %d pending knowledge chunks\n", published)
	return err
}

func loadKBConfig(envPath string) (kbConfig, error) {
	var vars map[string]string
	if envPath != "" {
		var err error
		vars, err = godotenv.Read(envPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return kbConfig{}, errors.New("could not read environment file: check permissions and dotenv syntax")
		}
	}
	get := func(key, fallback string) string {
		v := os.Getenv(key)
		if v == "" {
			v = vars[key]
		}
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
		return fallback
	}
	embedKey := get("EMBED_API_KEY", "")
	rerankKey := get("RERANK_API_KEY", "")
	if rerankKey == "" {
		rerankKey = embedKey
	}
	parseInt := func(key string, def int) int {
		if v, err := strconv.Atoi(get(key, "")); err == nil && v > 0 {
			return v
		}
		return def
	}
	parseFloat := func(key string, def float32) float32 {
		if v, err := strconv.ParseFloat(get(key, ""), 32); err == nil {
			return float32(v)
		}
		return def
	}
	subSplit := true
	if raw := get("SUBQUERY_SPLIT", ""); raw != "" {
		if b, err := strconv.ParseBool(raw); err == nil {
			subSplit = b
		}
	}
	return kbConfig{
		mysqlDSN:       get("MYSQL_DSN", "root:eihelp@tcp(127.0.0.1:3307)/eihelp?charset=utf8mb4&parseTime=True&loc=Local"),
		embedURL:       get("EMBED_BASE_URL", "https://api.siliconflow.cn/v1"),
		embedKey:       embedKey,
		rerankURL:      get("RERANK_BASE_URL", "https://api.siliconflow.cn/v1"),
		rerankKey:      rerankKey,
		rerankModel:    get("RERANK_MODEL", kb.DefaultRerankModel),
		recallTopK:     parseInt("RECALL_TOP_K", 50),
		rerankTopK:     parseInt("RERANK_TOP_K", 10),
		rerankMinScore: parseFloat("RERANK_MIN_SCORE", 0.3),
		faqMinScore:    parseFloat("FAQ_MIN_SCORE", 0.46),
		subquerySplit:  subSplit,
		milvusAddress:  get("MILVUS_ADDRESS", "127.0.0.1:19530"),
	}, nil
}

func openKnowledgeDB(ctx context.Context, dsn string) (*gorm.DB, error) {
	// Use a quiet logger from initialization onward; driver errors can echo DSN values.
	db, err := gorm.Open(mysql.New(mysql.Config{DSN: dsn, SkipInitializeWithVersion: true}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, errors.New("could not configure MySQL: check MYSQL_DSN")
	}
	pool, err := db.DB()
	if err != nil {
		return nil, errors.New("could not access MySQL connection pool")
	}
	connectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(connectCtx); err != nil {
		pool.Close()
		return nil, errors.New("could not connect to MySQL: check MYSQL_DSN and service status")
	}
	return db, nil
}

func openKnowledgeIndex(ctx context.Context, cfg kbConfig, collection string) (*kb.Milvus, error) {
	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	milvus, err := kb.NewMilvus(connectCtx, cfg.milvusAddress, collection)
	if err != nil {
		return nil, errors.New("could not connect to Milvus: check MILVUS_ADDRESS and service status")
	}
	return milvus, nil
}
