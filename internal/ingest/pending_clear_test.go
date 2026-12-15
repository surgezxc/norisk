package ingest

import (
	"testing"
	"time"
)

func TestPendingStore_Clear(t *testing.T) {
	store := NewPendingStore(time.Minute)
	defer store.Close()

	tok1, err := store.Put("sess-1", PendingImport{Source: "csv"})
	if err != nil {
		t.Fatalf("Put 1: %v", err)
	}
	tok2, err := store.Put("sess-2", PendingImport{Source: "csv"})
	if err != nil {
		t.Fatalf("Put 2: %v", err)
	}
	if store.Len() != 2 {
		t.Fatalf("Len before Clear = %d, want 2", store.Len())
	}

	store.Clear()

	if store.Len() != 0 {
		t.Fatalf("Len after Clear = %d, want 0", store.Len())
	}
	if _, err := store.Consume(tok1, "sess-1"); err != ErrPendingNotFound {
		t.Fatalf("Consume tok1 after Clear = %v, want ErrPendingNotFound", err)
	}
	if _, err := store.Consume(tok2, "sess-2"); err != ErrPendingNotFound {
		t.Fatalf("Consume tok2 after Clear = %v, want ErrPendingNotFound", err)
	}
}
