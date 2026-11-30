package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *store {
	t.Helper()

	st, err := openStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// The insert is the dedup, so a redelivered queued event must not look new.
func TestAddIsDedup(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	added, err := st.add(ctx, 42, "acme/widgets")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if !added {
		t.Error("first add reported an existing row")
	}

	added, err = st.add(ctx, 42, "acme/widgets")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if added {
		t.Error("second add reported a new row")
	}
}

// The whole point of moving off the in-memory map: a restart mid-provision
// must not let a redelivered event start a second instance.
func TestSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()

	st, err := openStore(path)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	before := time.Now().Add(-time.Second).Truncate(time.Second)
	if _, err := st.add(ctx, 7, "acme/widgets"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := openStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()

	inst, ok, err := st2.get(ctx, 7)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !ok {
		t.Fatal("record did not survive the reopen")
	}
	if inst.repo != "acme/widgets" {
		t.Errorf("repo = %q, want %q", inst.repo, "acme/widgets")
	}
	if inst.started.Before(before) {
		t.Errorf("started = %v, want at or after %v", inst.started, before)
	}

	added, err := st2.add(ctx, 7, "acme/widgets")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if added {
		t.Error("dedup did not survive the reopen")
	}
}

func TestGetMissing(t *testing.T) {
	st := newTestStore(t)

	if _, ok, err := st.get(context.Background(), 1); err != nil || ok {
		t.Fatalf("get on empty store: ok=%v err=%v", ok, err)
	}
}

func TestDeleteAndList(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	for _, id := range []int64{1, 2} {
		if _, err := st.add(ctx, id, "acme/widgets"); err != nil {
			t.Fatalf("add %d: %v", id, err)
		}
	}

	rows, err := st.list(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("list returned %d rows, want 2", len(rows))
	}

	if err := st.delete(ctx, 1); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, err := st.get(ctx, 1); err != nil || ok {
		t.Fatalf("get after delete: ok=%v err=%v", ok, err)
	}

	rows, err = st.list(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(rows) != 1 || rows[0].jobID != 2 {
		t.Fatalf("list = %+v, want only job 2", rows)
	}
}
