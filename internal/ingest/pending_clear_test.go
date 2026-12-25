package ingest

import (
	"testing"
	"time"

	"norisk/internal/domain"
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

func TestPendingStore_PurgeExternalID(t *testing.T) {
	store := NewPendingStore(time.Minute)
	defer store.Close()

	tokWithTarget, err := store.Put("sess-1", PendingImport{
		Source: "csv",
		Snapshot: &domain.ParsedSnapshot{
			Accounts: []domain.ParsedAccount{{ExternalID: "acc_erase_me"}},
		},
	})
	if err != nil {
		t.Fatalf("Put 1: %v", err)
	}
	tokOther, err := store.Put("sess-2", PendingImport{
		Source: "csv",
		Snapshot: &domain.ParsedSnapshot{
			Accounts: []domain.ParsedAccount{{ExternalID: "acc_keep"}},
		},
	})
	if err != nil {
		t.Fatalf("Put 2: %v", err)
	}

	store.PurgeExternalID("acc_erase_me")

	if store.Len() != 1 {
		t.Fatalf("Len after PurgeExternalID = %d, want 1", store.Len())
	}
	if _, err := store.Consume(tokWithTarget, "sess-1"); err != ErrPendingNotFound {
		t.Fatalf("expected purged entry to return ErrPendingNotFound, got %v", err)
	}
	if _, err := store.Consume(tokOther, "sess-2"); err != nil {
		t.Fatalf("expected unrelated entry to remain, got %v", err)
	}
}
