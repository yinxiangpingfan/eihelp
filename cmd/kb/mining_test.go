package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMiningScope(t *testing.T) {
	now := time.Date(2026, 1, 3, 18, 0, 0, 0, time.FixedZone("UTC-8", -8*3600))
	opts, err := parseMiningOptions(nil, "", now)
	if err != nil || len(opts.approvedIDs) != 0 || opts.from.Format(time.RFC3339) != "2026-01-03T00:00:00Z" || opts.until.Format(time.RFC3339) != "2026-01-04T00:00:00Z" {
		t.Fatalf("safe default: %+v %v", opts, err)
	}
	path := filepath.Join(t.TempDir(), "approved.txt")
	if err := os.WriteFile(path, []byte("# explicitly approved\n3, 1\n3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts, err = parseMiningOptions([]string{"-approved-file", path, "-from", "2026-01-01T08:00:00+08:00", "-until", "2026-01-02T00:00:00Z"}, "", now)
	if err != nil || !reflect.DeepEqual(opts.approvedIDs, []int64{1, 3}) || opts.from.Format(time.RFC3339) != "2026-01-01T00:00:00Z" {
		t.Fatalf("approved file/window: %+v %v", opts, err)
	}
	if _, err := parseMiningOptions([]string{"-approved-file", path}, "4", now); err == nil {
		t.Fatal("scope sources must not be combined")
	}
	for _, tc := range []struct {
		args  []string
		scope string
	}{
		{nil, "private-identifier"},
		{nil, "0,2"},
		{[]string{"-from", "2026-01-01T00:00:00Z"}, "1"},
		{[]string{"-from", "2025-01-01T00:00:00Z", "-until", "2026-01-01T00:00:00Z"}, "1"},
		{[]string{"-from", "2026-01-03T00:00:00Z", "-until", "2026-01-05T00:00:00Z"}, "1"},
	} {
		if _, err := parseMiningOptions(tc.args, tc.scope, now); err == nil || strings.Contains(err.Error(), "private-identifier") {
			t.Fatalf("invalid scope or window: %v", err)
		}
	}
}

func TestMiningNoScopeDoesNotLoadConfig(t *testing.T) {
	t.Setenv(envMiningApprovedIDs, "")
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("'malformed file"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runMining(t.Context(), []string{"-env", path}, &out); err != nil || !strings.Contains(out.String(), "no approved conversations") {
		t.Fatalf("no-scope no-op: %q %v", out.String(), err)
	}
}
