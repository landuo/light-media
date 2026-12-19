package app

import (
	"context"
	"testing"

	"light-media/internal/download"
)

func TestSaveIntentProgressSkipsUnchangedWrite(t *testing.T) {
	a := newTestApp(t)
	ctx := context.Background()
	original := Intent{ID: "intent-unchanged", State: "downloading", Hash: "abc", Progress: 0.5, UpdatedAt: "2000-01-01T00:00:00Z"}
	if err := a.Store.Put(ctx, "intent", original.ID, original); err != nil {
		t.Fatal(err)
	}
	got, terminal, err := a.saveIntentProgress(ctx, original.ID, download.Task{Hash: "abc", Progress: 0.5, TotalSize: 10, Completed: 5})
	if err != nil || terminal || got.State != "downloading" {
		t.Fatalf("unchanged progress: state=%s terminal=%v err=%v", got.State, terminal, err)
	}
	var stored Intent
	if err := a.Store.Get(ctx, "intent", original.ID, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.UpdatedAt != original.UpdatedAt {
		t.Fatal("an unchanged download task rewrote the intent")
	}

	got, terminal, err = a.saveIntentProgress(ctx, original.ID, download.Task{Hash: "abc", Progress: 0.75, TotalSize: 10, Completed: 7})
	if err != nil || terminal || got.Progress != 0.75 {
		t.Fatalf("changed progress: %+v terminal=%v err=%v", got, terminal, err)
	}
	if err := a.Store.Get(ctx, "intent", original.ID, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Progress != 0.75 || stored.UpdatedAt == original.UpdatedAt {
		t.Fatal("a changed download task did not persist")
	}
}
