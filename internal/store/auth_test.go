package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestAuthStoreSetupOnceAndSessions(t *testing.T) {
	st := openTestStore(t)

	// Fresh DB has no admin.
	has, err := st.HasAdmin()
	if err != nil {
		t.Fatalf("HasAdmin initial: %v", err)
	}
	if has {
		t.Fatal("HasAdmin initial = true, want false")
	}
	hash, err := st.GetAdminHash()
	if err != nil {
		t.Fatalf("GetAdminHash initial: %v", err)
	}
	if hash != "" {
		t.Fatalf("GetAdminHash initial = %q, want empty", hash)
	}

	// Empty hash must be rejected.
	if ok, err := st.SetAdminHashIfEmpty(""); err == nil || ok {
		t.Fatalf("SetAdminHashIfEmpty(\"\") = (%v, %v), want (false, error)", ok, err)
	}

	// Concurrent SetAdminHashIfEmpty: exactly one caller wins.
	const workers = 8
	var wg sync.WaitGroup
	wins := make(chan string, workers)
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			candidate := fmt.Sprintf("hash-%d", idx)
			ok, err := st.SetAdminHashIfEmpty(candidate)
			if err != nil {
				errs <- err
				return
			}
			if ok {
				wins <- candidate
			}
		}(i)
	}
	wg.Wait()
	close(wins)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent SetAdminHashIfEmpty err: %v", err)
	}
	var winner string
	winCount := 0
	for w := range wins {
		winner = w
		winCount++
	}
	if winCount != 1 {
		t.Fatalf("concurrent SetAdminHashIfEmpty winCount = %d, want 1", winCount)
	}

	// Repeated SetAdminHashIfEmpty after setup must return false, nil without overwriting.
	if ok, err := st.SetAdminHashIfEmpty("other-hash"); err != nil || ok {
		t.Fatalf("repeated SetAdminHashIfEmpty = (%v, %v), want (false, nil)", ok, err)
	}
	has, err = st.HasAdmin()
	if err != nil || !has {
		t.Fatalf("HasAdmin after setup = (%v, %v), want (true, nil)", has, err)
	}
	gotHash, err := st.GetAdminHash()
	if err != nil || gotHash != winner {
		t.Fatalf("GetAdminHash after setup = (%q, %v), want (%q, nil)", gotHash, err, winner)
	}

	// ResetAdmin clears admin hash so setup can run once again.
	if err := st.ResetAdmin(); err != nil {
		t.Fatalf("ResetAdmin: %v", err)
	}
	if has, err := st.HasAdmin(); err != nil || has {
		t.Fatalf("HasAdmin after ResetAdmin = (%v, %v), want (false, nil)", has, err)
	}
	if ok, err := st.SetAdminHashIfEmpty("new-admin-hash"); err != nil || !ok {
		t.Fatalf("SetAdminHashIfEmpty after ResetAdmin = (%v, %v), want (true, nil)", ok, err)
	}

	// Session lifecycle: create, get, expiry boundary (expires_at <= now -> ErrNotFound), delete, prune.
	base := time.Date(2026, 6, 1, 12, 0, 0, 123_456_789, time.UTC)
	exp1 := base.Add(24 * time.Hour)
	exp2 := base.Add(48 * time.Hour)
	expSubsecEarlier := base.Add(-500 * time.Millisecond)

	if err := st.CreateSession("", base, exp1); err == nil {
		t.Fatal("CreateSession empty tokenHash expected error, got nil")
	}
	if err := st.CreateSession("tok-1", base, exp1); err != nil {
		t.Fatalf("CreateSession tok-1: %v", err)
	}
	if err := st.CreateSession("tok-2", base, exp2); err != nil {
		t.Fatalf("CreateSession tok-2: %v", err)
	}
	if err := st.CreateSession("tok-expired", base.Add(-time.Hour), expSubsecEarlier); err != nil {
		t.Fatalf("CreateSession tok-expired: %v", err)
	}

	// Missing session returns ErrNotFound.
	if _, err := st.GetSession("missing", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession missing err = %v, want ErrNotFound", err)
	}

	// Valid before expiry (using non-UTC zone to verify UTC normalization).
	loc := time.FixedZone("UTC+2", 2*3600)
	gotSess, err := st.GetSession("tok-1", exp1.Add(-time.Nanosecond).In(loc))
	if err != nil {
		t.Fatalf("GetSession tok-1 before expiry: %v", err)
	}
	if gotSess.TokenHash != "tok-1" || !gotSess.CreatedAt.Equal(base) || !gotSess.ExpiresAt.Equal(exp1) {
		t.Fatalf("GetSession tok-1 = %+v, want created=%v expires=%v", gotSess, base, exp1)
	}
	if gotSess.CreatedAt.Location() != time.UTC || gotSess.ExpiresAt.Location() != time.UTC {
		t.Fatalf("session times not UTC: created=%v expires=%v", gotSess.CreatedAt.Location(), gotSess.ExpiresAt.Location())
	}

	// Exact expiry boundary (now == expires_at) must return ErrNotFound.
	if _, err := st.GetSession("tok-1", exp1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession at exact expiry err = %v, want ErrNotFound", err)
	}
	// After expiry must return ErrNotFound.
	if _, err := st.GetSession("tok-1", exp1.Add(time.Second)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession after expiry err = %v, want ErrNotFound", err)
	}

	// Prune expired sessions at exp1: should delete tok-expired and tok-1 (expires_at <= exp1), keeping tok-2.
	pruned, err := st.DeleteExpiredSessions(exp1)
	if err != nil {
		t.Fatalf("DeleteExpiredSessions: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("DeleteExpiredSessions pruned = %d, want 2", pruned)
	}
	if _, err := st.GetSession("tok-2", exp1); err != nil {
		t.Fatalf("GetSession tok-2 after prune: %v", err)
	}

	// DeleteSession deletes tok-2 and is idempotent.
	if err := st.DeleteSession("tok-2"); err != nil {
		t.Fatalf("DeleteSession tok-2: %v", err)
	}
	if _, err := st.GetSession("tok-2", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSession tok-2 after delete err = %v, want ErrNotFound", err)
	}
	if err := st.DeleteSession("tok-2"); err != nil {
		t.Fatalf("DeleteSession idempotent err = %v, want nil", err)
	}
}
