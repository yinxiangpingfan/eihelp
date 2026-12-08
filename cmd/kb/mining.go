package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yinxiangpingfan/eihelp/internal/config"
	"github.com/yinxiangpingfan/eihelp/internal/kb"
	"github.com/yinxiangpingfan/eihelp/internal/llm"
	"github.com/yinxiangpingfan/eihelp/internal/store"
)

const (
	envMiningApprovedIDs = "KB_MINING_APPROVED_IDS"
	miningUsage          = "usage: kb mine [-env .env] [-approved-file path] [-from RFC3339 -until RFC3339]"
	maxMiningScopeBytes  = 16 * 1024
)

type miningOptions struct {
	envPath     string
	approvedIDs []int64
	from, until time.Time
}

func runMining(ctx context.Context, args []string, out io.Writer) error {
	opts, err := parseMiningOptions(args, os.Getenv(envMiningApprovedIDs), time.Now())
	if errors.Is(err, flag.ErrHelp) {
		_, err = fmt.Fprintln(out, miningUsage)
		return err
	}
	if err != nil {
		return err
	}
	if len(opts.approvedIDs) == 0 {
		_, err := fmt.Fprintln(out, "mining skipped: no approved conversations")
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	cfg, err := config.Load(opts.envPath)
	if err != nil {
		return err
	}
	extract, err := llm.NewFactory(cfg).Extract(ctx)
	if err != nil {
		return errors.New("could not configure extraction model")
	}
	db, err := openKnowledgeDB(ctx, cfg.MySQLDSN)
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return errors.New("could not access MySQL connection pool")
	}
	defer sqlDB.Close()
	miner := kb.Miner{Repo: store.NewRepo(db), Model: extract}
	result, err := miner.Run(ctx, opts.approvedIDs, opts.from, opts.until)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "mining %s to %s: %d conversations, %d batches, %d valid pairs, %d invalid pairs, %d newly kept\n",
		opts.from.Format(time.RFC3339), opts.until.Format(time.RFC3339), result.Conversations, result.Batches, result.Accepted, result.Rejected, result.Kept)
	return err
}

func parseMiningOptions(args []string, allowlist string, now time.Time) (miningOptions, error) {
	var opts miningOptions
	var path, from, until string
	flags := flag.NewFlagSet("mine", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&opts.envPath, "env", ".env", "database and extraction configuration")
	flags.StringVar(&path, "approved-file", "", "file of approved conversation IDs")
	flags.StringVar(&from, "from", "", "inclusive start (RFC3339)")
	flags.StringVar(&until, "until", "", "exclusive end (RFC3339)")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, errors.New(miningUsage)
	}
	if (from == "") != (until == "") {
		return opts, errors.New("set both -from and -until")
	}
	if from == "" {
		opts.until = now.UTC().Truncate(24 * time.Hour)
		opts.from = opts.until.Add(-24 * time.Hour)
	} else {
		start, firstErr := time.Parse(time.RFC3339, from)
		end, lastErr := time.Parse(time.RFC3339, until)
		if firstErr != nil || lastErr != nil || start.IsZero() || !start.Before(end) || end.After(now) || end.Sub(start) > store.MaxMiningWindow {
			return opts, errors.New("expected a past or current RFC3339 window with positive duration of at most 31 days")
		}
		opts.from, opts.until = start.UTC(), end.UTC()
	}
	if path != "" {
		if strings.TrimSpace(allowlist) != "" {
			return opts, errors.New("set either -approved-file or " + envMiningApprovedIDs + ", not both")
		}
		src, err := os.Open(path)
		if err != nil {
			return opts, errors.New("could not open approved IDs file")
		}
		defer src.Close()
		info, err := src.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxMiningScopeBytes {
			return opts, errors.New("approved IDs must be a regular file of at most 16 KiB")
		}
		raw, err := io.ReadAll(io.LimitReader(src, maxMiningScopeBytes+1))
		if err != nil || len(raw) > maxMiningScopeBytes {
			return opts, errors.New("could not read bounded approved IDs file")
		}
		var lines []string
		for line := range strings.SplitSeq(string(raw), "\n") {
			line, _, _ = strings.Cut(line, "#")
			lines = append(lines, line)
		}
		allowlist = strings.Join(lines, "\n")
	}
	if len(allowlist) > maxMiningScopeBytes {
		return opts, errors.New("approved IDs exceed 16 KiB")
	}
	fields := strings.FieldsFunc(allowlist, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	if len(fields) > store.MaxApprovedConversations {
		return opts, errors.New("at most 500 approved conversation IDs are allowed")
	}
	for _, field := range fields {
		id, err := strconv.ParseInt(field, 10, 64)
		if err != nil || id <= 0 {
			return opts, errors.New("approved conversation IDs must be positive integers")
		}
		opts.approvedIDs = append(opts.approvedIDs, id)
	}
	slices.Sort(opts.approvedIDs)
	opts.approvedIDs = slices.Compact(opts.approvedIDs)
	return opts, nil
}
