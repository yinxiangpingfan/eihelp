package store_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/yinxiangpingfan/eihelp/internal/store"
	"github.com/yinxiangpingfan/eihelp/internal/store/storetest"
)

func TestCheckpointStore_SetGetOverwriteDelete(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	cs := repo.CheckpointStore()
	ctx := context.Background()

	got, ok, err := cs.Get(ctx, "conv:100")
	if err != nil {
		t.Fatalf("get missing: %v", err)
	}
	if ok || got != nil {
		t.Fatalf("want missing checkpoint, got ok=%v data=%v", ok, got)
	}

	payload1 := []byte(`{"intent":"订单","steps":1}`)
	if err := cs.Set(ctx, "conv:100", payload1); err != nil {
		t.Fatalf("set 1: %v", err)
	}
	got, ok, err = cs.Get(ctx, "conv:100")
	if err != nil || !ok {
		t.Fatalf("get 1: ok=%v err=%v", ok, err)
	}
	if !bytes.Equal(got, payload1) {
		t.Fatalf("get 1 mismatch: got %q want %q", got, payload1)
	}

	// 验证返回副本不可变性
	got[0] = 'X'
	gotAgain, _, err := cs.Get(ctx, "conv:100")
	if err != nil || !bytes.Equal(gotAgain, payload1) {
		t.Fatalf("stored bytes mutated: got %q", gotAgain)
	}

	// 覆盖写
	payload2 := []byte(`{"intent":"物流","steps":2}`)
	if err := cs.Set(ctx, "conv:100", payload2); err != nil {
		t.Fatalf("set 2: %v", err)
	}
	got, ok, err = cs.Get(ctx, "conv:100")
	if err != nil || !ok || !bytes.Equal(got, payload2) {
		t.Fatalf("overwrite mismatch: ok=%v err=%v got=%q", ok, err, got)
	}

	// 删除
	if err := cs.Delete(ctx, "conv:100"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	_, ok, err = cs.Get(ctx, "conv:100")
	if err != nil || ok {
		t.Fatalf("want deleted, got ok=%v err=%v", ok, err)
	}
}

func TestCheckpointStore_EmptyIDRejected(t *testing.T) {
	repo := store.NewRepo(storetest.NewDB(t))
	cs := repo.CheckpointStore()
	ctx := context.Background()

	if _, _, err := cs.Get(ctx, "  "); err == nil {
		t.Fatal("want error on empty Get id")
	}
	if err := cs.Set(ctx, "", []byte("a")); err == nil {
		t.Fatal("want error on empty Set id")
	}
	if err := cs.Delete(ctx, ""); err == nil {
		t.Fatal("want error on empty Delete id")
	}
}
