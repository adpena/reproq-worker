package queue

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
)

func TestReplayPreservesExpiryAndRefusesProtectedSource(t *testing.T) {
	ctx, pool, service, queue := ownedFencedQueue(t)
	// Same hash is intentional. Replay-by-hash must refuse the newest
	// protected row without falling back to an older replayable row.
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(queue)))
	insert := func(metadata, ttl string) int64 {
		t.Helper()
		var id int64
		err := pool.QueryRow(ctx, `
			INSERT INTO public.task_runs (spec_version,spec_hash,queue_name,spec_json,status,metadata_json,expires_at)
			VALUES (1,$1,$2,'{"task_path":"myapp.tasks.example"}','SUCCESSFUL',
			        $3::jsonb,clock_timestamp()+$4::interval)
			RETURNING result_id`, hash, queue, metadata, ttl).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	allowed := insert(`{}`, "1 hour")
	copyID, err := service.Replay(ctx, allowed)
	if err != nil {
		t.Fatal(err)
	}
	var sameExpiry bool
	err = pool.QueryRow(ctx, `
		SELECT copy.expires_at=source.expires_at
		FROM public.task_runs copy CROSS JOIN public.task_runs source
		WHERE copy.result_id=$1 AND source.result_id=$2`, copyID, allowed).Scan(&sameExpiry)
	if err != nil || !sameExpiry {
		t.Fatalf("expected original expiry: match=%t err=%v", sameExpiry, err)
	}
	for _, value := range []string{`{"reproq_replay_policy":"deny"}`, `{"reproq_replay_policy":null}`, `[]`} {
		blocked := insert(value, "1 hour")
		if _, err := service.Replay(ctx, blocked); !errors.Is(err, ErrReplayProtected) {
			t.Fatalf("expected protected replay by ID, got %v", err)
		}
		if _, _, err := service.ReplayBySpecHash(ctx, hash); !errors.Is(err, ErrReplayProtected) {
			t.Fatalf("expected protected replay by hash, got %v", err)
		}
	}
	expired := insert(`{}`, "-1 hour")
	if _, err := service.Replay(ctx, expired); !errors.Is(err, ErrReplayExpired) {
		t.Fatalf("expected expired replay by ID, got %v", err)
	}
	if _, _, err := service.ReplayBySpecHash(ctx, hash); !errors.Is(err, ErrReplayExpired) {
		t.Fatalf("expected expired replay by hash, got %v", err)
	}
	var copies int
	err = pool.QueryRow(ctx, "SELECT count(*) FROM public.task_runs WHERE queue_name=$1 AND status='READY'", queue).Scan(&copies)
	if err != nil || copies != 1 {
		t.Fatalf("expected one admitted copy: count=%d err=%v", copies, err)
	}
}
