package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reproq-worker/internal/testdatabase"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestHasDueTasksUsesClaimTimeAndQueueFilters(t *testing.T) {
	ctx, pool, service, selected := ownedFencedQueue(t)
	_, _, _, other := ownedFencedQueue(t)
	future := insertFencedFixture(t, pool, selected, 0, nil, nil, 0)
	expired := insertFencedFixture(t, pool, selected, 1, nil, nil, 0)
	exhausted := insertFencedFixture(t, pool, selected, 2, nil, nil, 0)
	insertFencedFixture(t, pool, other, 0, nil, nil, 0)
	if _, err := pool.Exec(ctx, `UPDATE public.task_runs SET
		run_after=CASE WHEN result_id=$1 THEN clock_timestamp()+interval '1 hour' ELSE NULL END,
		expires_at=CASE WHEN result_id=$2 THEN clock_timestamp()-interval '1 hour' ELSE NULL END,
		attempts=CASE WHEN result_id=$3 THEN max_attempts ELSE attempts END
		WHERE result_id IN ($1,$2,$3)`, future, expired, exhausted); err != nil {
		t.Fatal(err)
	}
	if due, err := service.HasDueTasks(ctx, []string{selected}); err != nil || due {
		t.Fatalf("selected queue due = %t, %v", due, err)
	}
	if due, err := service.HasDueTasks(ctx, []string{selected, other}); err != nil || !due {
		t.Fatalf("ready row in second selected queue due = %t, %v", due, err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO public.reproq_queue_controls(queue_name, paused) VALUES($1, true)", other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DELETE FROM public.reproq_queue_controls WHERE queue_name=$1", other); err != nil {
			t.Error(err)
		}
	})
	if due, err := service.HasDueTasks(ctx, []string{selected, other}); err != nil || due {
		t.Fatalf("only paused work due = %t, %v", due, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE public.task_runs SET run_after=clock_timestamp()-interval '1 second' WHERE result_id=$1", future); err != nil {
		t.Fatal(err)
	}
	if due, err := service.HasDueTasks(ctx, []string{selected}); err != nil || !due {
		t.Fatalf("formerly scheduled row due = %t, %v", due, err)
	}
	if task, err := service.Claim(ctx, "probe-fixture", selected, 60, 0); err != nil || task == nil || task.ResultID != future {
		t.Fatalf("fenced claim after probe = %v, %v", task, err)
	}
}

func TestHasDueTasksSkipsLiveSharedKeyHoldersAcrossQueues(t *testing.T) {
	for _, mode := range []string{"lock", "concurrency"} {
		t.Run(mode, func(t *testing.T) {
			ctx, pool, service, selected := ownedFencedQueue(t)
			_, _, _, other := ownedFencedQueue(t)
			var lock, concurrency *string
			if mode == "lock" {
				lock = &selected
			} else {
				concurrency = &selected
			}
			holderID := insertFencedFixture(t, pool, other, 0, lock, concurrency, 1)
			holder, err := service.Claim(ctx, "key-holder", other, 60, 0)
			if err != nil || holder == nil || holder.ResultID != holderID {
				t.Fatalf("claim holder = %v, %v", holder, err)
			}
			// A queued row with no individual cap still obeys the holder's cap.
			blocked := insertFencedFixture(t, pool, selected, 0, lock, concurrency, 0)
			if due, err := service.HasDueTasks(ctx, []string{selected}); err != nil || due {
				t.Fatalf("blocked work reported due = %t, %v", due, err)
			}
			if task, err := service.Claim(ctx, "next-worker", selected, 60, 0); !errors.Is(err, ErrNoTasks) || task != nil {
				t.Fatalf("claim while held = %v, %v", task, err)
			}
			runnable := insertFencedFixture(t, pool, selected, 1, nil, nil, 0)
			if due, err := service.HasDueTasks(ctx, []string{selected}); err != nil || !due {
				t.Fatalf("unrelated work reported due = %t, %v", due, err)
			}
			if task, err := service.Claim(ctx, "next-worker", selected, 60, 0); err != nil || task == nil || task.ResultID != runnable {
				t.Fatalf("claim unrelated work = %v, %v", task, err)
			}
			if _, err := pool.Exec(ctx, "UPDATE public.task_runs SET leased_until=clock_timestamp()-interval '1 second' WHERE result_id=$1", holderID); err != nil {
				t.Fatal(err)
			}
			if due, err := service.HasDueTasks(ctx, []string{selected}); err != nil || !due {
				t.Fatalf("work after holder expiry reported due = %t, %v", due, err)
			}
			if task, err := service.Claim(ctx, "next-worker", selected, 60, 0); err != nil || task == nil || task.ResultID != blocked {
				t.Fatalf("claim after holder expiry = %v, %v", task, err)
			}
		})
	}
}

func TestClaimOnlyRechecksCapacityForSharedKeys(t *testing.T) {
	ctx, fixture, _, name := ownedFencedQueue(t)
	unkeyed := insertFencedFixture(t, fixture, name, 2, nil, nil, 0)
	key := name + ":unlimited"
	keyed := insertFencedFixture(t, fixture, name, 1, nil, &key, 0)

	trace := &historyQueryTrace{}
	configuration := fixture.Config()
	configuration.MinConns = 0
	configuration.MinIdleConns = 0
	configuration.MaxConns = 1
	configuration.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, configuration)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	service, err := NewService(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}

	before := trace.calls.Load()
	task, err := service.Claim(ctx, "claim-probe", name, 60, 0)
	if err != nil || task == nil || task.ResultID != unkeyed {
		t.Fatalf("claim unkeyed = %v, %v", task, err)
	}
	unkeyedCalls := trace.calls.Load() - before
	before = trace.calls.Load()
	task, err = service.Claim(ctx, "claim-probe", name, 60, 0)
	if err != nil || task == nil || task.ResultID != keyed {
		t.Fatalf("claim keyed = %v, %v", task, err)
	}
	keyedCalls := trace.calls.Load() - before
	t.Logf("claim SQL calls: unkeyed=%d keyed=%d", unkeyedCalls, keyedCalls)
	if keyedCalls-unkeyedCalls != 2 {
		t.Fatalf("expected advisory lock and capacity check only for keyed work; unkeyed=%d keyed=%d",
			unkeyedCalls, keyedCalls)
	}
}

func TestQueueIntegration(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to connect to DB: %v", err)
	}
	defer pool.Close()

	// Cleanup
	pool.Exec(ctx, "DELETE FROM task_runs")
	pool.Exec(ctx, "DELETE FROM reproq_workers")

	s := newTestService(t, pool)

	// 1. Enqueue Task
	taskPath := "myapp.tasks.test"
	specJSON := `{"task_path": "myapp.tasks.test", "args": [1], "kwargs": {}}`
	specHash := "testhash64000000000000000000000000000000000000000000000000000000" // 64 chars
	var resultID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, task_path)
		VALUES (1,$1, 'default', $2, 'READY', NOW(), $3)
		RETURNING result_id
	`, specHash, specJSON, taskPath).Scan(&resultID)
	if err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	// 2. Claim Task
	workerID := "test-worker-1"
	task, err := s.Claim(ctx, workerID, "default", 300, 0)
	if err != nil {
		t.Fatalf("failed to claim: %v", err)
	}
	if task.ResultID != resultID {
		t.Errorf("expected resultID %d, got %d", resultID, task.ResultID)
	}
	if task.LeasedBy == nil || *task.LeasedBy != workerID {
		t.Errorf("expected leased_by %s, got %v", workerID, task.LeasedBy)
	}
	if task.TaskPath == nil || *task.TaskPath != taskPath {
		t.Errorf("expected task_path %s, got %v", taskPath, task.TaskPath)
	}

	// 3. Heartbeat
	cancelled, err := s.Heartbeat(ctx, task.ResultID, workerID, task.LeaseToken, 600)
	if err != nil {
		t.Errorf("heartbeat failed: %v", err)
	}
	if cancelled {
		t.Error("expected cancelled=false, got true")
	}

	// 4. Complete Success with Fencing (Correct Worker)
	err = s.CompleteSuccess(ctx, task.ResultID, workerID, task.LeaseToken, json.RawMessage(`{"res":"ok"}`), nil)
	if err != nil {
		t.Errorf("completion failed: %v", err)
	}

	// 5. Verify Fencing (Wrong Worker tries to update completed task)
	err = s.CompleteSuccess(ctx, task.ResultID, "wrong-worker", task.LeaseToken, json.RawMessage(`{}`), nil)
	if err == nil {
		t.Error("expected fencing error for wrong worker, got nil")
	}
}

func TestQueuePausePreventsClaim(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to connect to DB: %v", err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	pool.Exec(ctx, "DELETE FROM reproq_queue_controls")

	_, err = pool.Exec(ctx, `
		INSERT INTO reproq_queue_controls (queue_name, paused, paused_at)
		VALUES ('paused', TRUE, NOW())
	`)
	if err != nil {
		t.Fatalf("failed to pause queue: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after)
		VALUES (1,$1, 'paused', '{"task_path":"myapp.tasks.pause","args":[],"kwargs":{}}', 'READY', NOW())
	`, "pausehash"+strings.Repeat("0", 55))
	if err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	s := newTestService(t, pool)
	_, err = s.Claim(ctx, "w1", "paused", 60, 0)
	if !errors.Is(err, ErrNoTasks) {
		t.Fatalf("expected ErrNoTasks for paused queue, got %v", err)
	}
}

func TestConcurrencyLimitBlocksClaim(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to connect to DB: %v", err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")

	specJSON := `{"task_path":"myapp.tasks.limit","args":[],"kwargs":{}}`
	_, err = pool.Exec(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, concurrency_key, concurrency_limit)
		VALUES (1,$1, 'default', $2, 'READY', NOW(), 'user:1', 1),
		       (1,$3, 'default', $2, 'READY', NOW(), 'user:1', 1)
	`, "limit1"+strings.Repeat("0", 58), specJSON, "limit2"+strings.Repeat("1", 58))
	if err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	s := newTestService(t, pool)
	task, err := s.Claim(ctx, "w1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim first task: %v", err)
	}
	if task == nil {
		t.Fatal("expected first task, got nil")
	}

	_, err = s.Claim(ctx, "w2", "default", 60, 0)
	if !errors.Is(err, ErrNoTasks) {
		t.Fatalf("expected ErrNoTasks due to concurrency limit, got %v", err)
	}
}

func TestRetryLifecycle(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	// Enqueue with max_attempts = 2
	var id int64
	specHash := "retryhash" + strings.Repeat("0", 55)
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, max_attempts)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.retry"}', 'READY', NOW(), 2)
		RETURNING result_id
	`, specHash).Scan(&id)
	if err != nil {
		t.Fatalf("failed to enqueue retry task: %v", err)
	}

	// Claim and Fail (Attempt 1)
	task, err := s.Claim(ctx, "w1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim task for retry: %v", err)
	}
	if task == nil {
		t.Fatal("expected task, got nil")
	}
	_, err = s.CompleteFailure(ctx, task.ResultID, "w1", task.LeaseToken, json.RawMessage(`{"err":"msg"}`), true, time.Now().Add(-time.Second), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Verify status is READY (for retry)
	var status string
	pool.QueryRow(ctx, "SELECT status FROM task_runs WHERE result_id = $1", task.ResultID).Scan(&status)
	if status != "READY" {
		t.Errorf("expected READY for retry, got %s", status)
	}

	// Claim and Fail (Attempt 2 - exhausted)
	task, err = s.Claim(ctx, "w2", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim retry task attempt 2: %v", err)
	}
	if task == nil {
		t.Fatal("expected task on attempt 2, got nil")
	}
	// Even an infrastructure caller asking to retry must not exceed the budget.
	if _, err := s.CompleteFailure(ctx, task.ResultID, "w2", task.LeaseToken, json.RawMessage(`{"err":"msg"}`), true, time.Now(), nil); err != nil {
		t.Fatalf("failed to complete failure: %v", err)
	}

	pool.QueryRow(ctx, "SELECT status FROM task_runs WHERE result_id = $1", task.ResultID).Scan(&status)
	if status != "FAILED" {
		t.Errorf("expected FAILED after exhaustion, got %s", status)
	}
}

func TestPriorityAgingClaim(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	// Case 1: Aging disabled, higher priority wins.
	var highID int64
	var lowID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, priority, enqueued_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.aging"}', 'READY', NOW(), 10, NOW())
		RETURNING result_id
	`, "aging_high"+strings.Repeat("1", 54)).Scan(&highID)
	if err != nil {
		t.Fatalf("failed to enqueue high priority task: %v", err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, priority, enqueued_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.aging"}', 'READY', NOW(), 0, NOW() - INTERVAL '120 seconds')
		RETURNING result_id
	`, "aging_low"+strings.Repeat("2", 55)).Scan(&lowID)
	if err != nil {
		t.Fatalf("failed to enqueue low priority task: %v", err)
	}

	task, err := s.Claim(ctx, "w-aging-1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim without aging: %v", err)
	}
	if task.ResultID != highID {
		t.Errorf("expected high priority task %d, got %d", highID, task.ResultID)
	}

	// Cleanup for aging-enabled case.
	pool.Exec(ctx, "DELETE FROM task_runs")

	// Case 2: Aging enabled, older low-priority wins.
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, priority, enqueued_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.aging"}', 'READY', NOW(), 10, NOW())
		RETURNING result_id
	`, "aging_high2"+strings.Repeat("3", 53)).Scan(&highID)
	if err != nil {
		t.Fatalf("failed to enqueue high priority task: %v", err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, priority, enqueued_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.aging"}', 'READY', NOW(), 0, NOW() - INTERVAL '120 seconds')
		RETURNING result_id
	`, "aging_low2"+strings.Repeat("4", 54)).Scan(&lowID)
	if err != nil {
		t.Fatalf("failed to enqueue low priority task: %v", err)
	}

	task, err = s.Claim(ctx, "w-aging-2", "default", 60, 10)
	if err != nil {
		t.Fatalf("failed to claim with aging: %v", err)
	}
	if task.ResultID != lowID {
		t.Errorf("expected aged low priority task %d, got %d", lowID, task.ResultID)
	}
}

func TestRateLimitingClaim(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	pool.Exec(ctx, "DELETE FROM rate_limits")
	s := newTestService(t, pool)

	taskPath := "myapp.tasks.rate"
	specJSON := `{"task_path":"myapp.tasks.rate","args":[],"kwargs":{}}`
	_, err = pool.Exec(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, priority, enqueued_at, task_path)
		VALUES (1,$1, 'default', $2, 'READY', NOW(), 0, NOW(), $3)
	`, "rate_limit"+strings.Repeat("5", 54), specJSON, taskPath)
	if err != nil {
		t.Fatalf("failed to enqueue task: %v", err)
	}

	// Task rate limit takes precedence over queue/global.
	_, err = pool.Exec(ctx, `
		INSERT INTO rate_limits (key, tokens_per_second, burst_size, current_tokens, last_refilled_at)
		VALUES ('task:myapp.tasks.rate', 1, 1, 0, NOW())
	`)
	if err != nil {
		t.Fatalf("failed to insert rate limit: %v", err)
	}

	task, err := s.Claim(ctx, "w-rate-1", "default", 60, 0)
	if err == nil || task != nil {
		t.Fatalf("expected rate limit to block claim, got task=%v err=%v", task, err)
	}
	if !errors.Is(err, ErrNoTasks) {
		t.Fatalf("expected ErrNoTasks due to rate limit, got %v", err)
	}

	// Add a token -> claim should succeed.
	_, err = pool.Exec(ctx, `
		UPDATE rate_limits
		SET current_tokens = 1, last_refilled_at = NOW()
		WHERE key = 'task:myapp.tasks.rate'
	`)
	if err != nil {
		t.Fatalf("failed to update rate limit: %v", err)
	}

	_, err = s.Claim(ctx, "w-rate-2", "default", 60, 0)
	if err != nil {
		t.Fatalf("expected claim to succeed, got %v", err)
	}

	var tokens float64
	err = pool.QueryRow(ctx, "SELECT current_tokens FROM rate_limits WHERE key = 'task:myapp.tasks.rate'").Scan(&tokens)
	if err != nil {
		t.Fatalf("failed to read tokens: %v", err)
	}
	if tokens != 0 {
		t.Errorf("expected tokens to decrement to 0, got %v", tokens)
	}
}

func TestWorkflowChordRelease(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	pool.Exec(ctx, "DELETE FROM rate_limits")
	s := newTestService(t, pool)

	var workflowID string
	if err := pool.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&workflowID); err != nil {
		t.Fatalf("failed to allocate owned workflow ID: %v", err)
	}
	defer func() {
		if _, err := pool.Exec(ctx, "DELETE FROM task_runs WHERE workflow_id=$1", workflowID); err != nil {
			t.Errorf("failed to clean owned workflow tasks: %v", err)
		}
		if _, err := pool.Exec(ctx, "DELETE FROM workflow_runs WHERE workflow_id=$1", workflowID); err != nil {
			t.Errorf("failed to clean owned workflow: %v", err)
		}
	}()

	var id1 int64
	var id2 int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, workflow_id, leased_by, started_at, leased_until, lease_token)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.workflow"}', 'RUNNING', NOW(), $2, 'w1', NOW(), NOW()+INTERVAL '1 minute', gen_random_uuid())
		RETURNING result_id
	`, "wf1"+strings.Repeat("a", 61), workflowID).Scan(&id1)
	if err != nil {
		t.Fatalf("failed to insert task 1: %v", err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, workflow_id, leased_by, started_at, leased_until, lease_token)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.workflow"}', 'RUNNING', NOW(), $2, 'w1', NOW(), NOW()+INTERVAL '1 minute', gen_random_uuid())
		RETURNING result_id
	`, "wf2"+strings.Repeat("b", 61), workflowID).Scan(&id2)
	if err != nil {
		t.Fatalf("failed to insert task 2: %v", err)
	}

	var callbackID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, workflow_id, wait_count)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.workflow"}', 'WAITING', NOW(), $2, 2)
		RETURNING result_id
	`, "wf_cb"+strings.Repeat("c", 59), workflowID).Scan(&callbackID)
	if err != nil {
		t.Fatalf("failed to insert callback task: %v", err)
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO workflow_runs (workflow_id, expected_count, success_count, failure_count, callback_result_id, status)
		VALUES ($1, 2, 0, 0, $2, 'RUNNING')
	`, workflowID, callbackID)
	if err != nil {
		t.Fatalf("failed to insert workflow run: %v", err)
	}

	if err := s.CompleteSuccess(ctx, id1, "w1", testLeaseToken(t, pool, id1), json.RawMessage(`{"ok": true}`), nil); err != nil {
		t.Fatalf("complete success task 1: %v", err)
	}

	var wfStatus string
	var successCount int
	var failureCount int
	err = pool.QueryRow(ctx, `
		SELECT status, success_count, failure_count FROM workflow_runs
		WHERE workflow_id = $1
	`, workflowID).Scan(&wfStatus, &successCount, &failureCount)
	if err != nil {
		t.Fatalf("failed to read workflow after first completion: %v", err)
	}
	if successCount != 1 {
		t.Errorf("expected success_count 1, got %d", successCount)
	}
	if failureCount != 0 {
		t.Errorf("expected failure_count 0, got %d", failureCount)
	}

	var callbackStatus string
	err = pool.QueryRow(ctx, `
		SELECT status FROM task_runs
		WHERE result_id = $1
	`, callbackID).Scan(&callbackStatus)
	if err != nil {
		t.Fatalf("failed to read callback status after first completion: %v", err)
	}
	if callbackStatus != "WAITING" {
		t.Errorf("expected callback status WAITING, got %s", callbackStatus)
	}

	if err := s.CompleteSuccess(ctx, id2, "w1", testLeaseToken(t, pool, id2), json.RawMessage(`{"ok": true}`), nil); err != nil {
		t.Fatalf("complete success task 2: %v", err)
	}

	err = pool.QueryRow(ctx, `
		SELECT status, success_count, failure_count FROM workflow_runs
		WHERE workflow_id = $1
	`, workflowID).Scan(&wfStatus, &successCount, &failureCount)
	if err != nil {
		t.Fatalf("failed to read workflow after second completion: %v", err)
	}
	if successCount != 2 {
		t.Errorf("expected success_count 2, got %d", successCount)
	}
	if failureCount != 0 {
		t.Errorf("expected failure_count 0, got %d", failureCount)
	}

	err = pool.QueryRow(ctx, `
		SELECT status FROM task_runs
		WHERE result_id = $1
	`, callbackID).Scan(&callbackStatus)
	if err != nil {
		t.Fatalf("failed to read callback status after second completion: %v", err)
	}
	if callbackStatus != "READY" {
		t.Errorf("expected callback status READY, got %s", callbackStatus)
	}
}

func TestWorkerRegistration(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM reproq_workers")
	s := newTestService(t, pool)

	err = s.RegisterWorker(ctx, "w1", "host1", 10, []string{"q1"}, "1.0.0")
	if err != nil {
		t.Fatalf("failed to register worker: %v", err)
	}

	var count int
	pool.QueryRow(ctx, "SELECT COUNT(*) FROM reproq_workers WHERE worker_id = 'w1'").Scan(&count)
	if count != 1 {
		t.Errorf("expected 1 worker, got %d", count)
	}

	err = s.UpdateWorkerHeartbeat(ctx, "w1")
	if err != nil {
		t.Errorf("failed to update heartbeat: %v", err)
	}
}

func TestRequestCancel(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	specHash := "cancelhash" + strings.Repeat("0", 54)
	_, err = pool.Exec(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.cancel"}', 'READY', NOW())
	`, specHash)
	if err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}

	task, err := s.Claim(ctx, "w-cancel-1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim task: %v", err)
	}

	updated, err := s.RequestCancel(ctx, task.ResultID)
	if err != nil {
		t.Fatalf("request cancel failed: %v", err)
	}
	if updated != 1 {
		t.Fatalf("expected 1 row updated, got %d", updated)
	}

	var cancelRequested bool
	err = pool.QueryRow(ctx, "SELECT cancel_requested FROM task_runs WHERE result_id = $1", task.ResultID).Scan(&cancelRequested)
	if err != nil {
		t.Fatalf("failed to read cancel_requested: %v", err)
	}
	if !cancelRequested {
		t.Fatal("expected cancel_requested to be true")
	}

	updated, err = s.RequestCancel(ctx, task.ResultID+9999)
	if err != nil {
		t.Fatalf("request cancel on missing task failed: %v", err)
	}
	if updated != 0 {
		t.Fatalf("expected 0 rows updated, got %d", updated)
	}
}

func TestTriageLifecycle(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	specHash := "triagehash" + strings.Repeat("1", 54)
	_, err = pool.Exec(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, max_attempts)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.triage","args":[]}', 'READY', NOW(), 1)
	`, specHash)
	if err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}

	task, err := s.Claim(ctx, "w-triage-1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim task: %v", err)
	}

	_, err = s.CompleteFailure(ctx, task.ResultID, "w-triage-1", task.LeaseToken, json.RawMessage(`{"message":"boom"}`), false, time.Now(), nil)
	if err != nil {
		t.Fatalf("failed to complete failure: %v", err)
	}

	items, err := s.ListFailedTasks(ctx, 10, "default")
	if err != nil {
		t.Fatalf("list failed tasks: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 failed task, got %d", len(items))
	}
	if items[0].LastError == nil || *items[0].LastError != "boom" {
		t.Fatalf("expected last_error boom, got %v", items[0].LastError)
	}
	if items[0].FailedAt == nil {
		t.Fatal("expected failed_at to be set")
	}

	detail, err := s.InspectFailedTask(ctx, task.ResultID)
	if err != nil {
		t.Fatalf("inspect failed task: %v", err)
	}
	if len(detail.SpecJSON) == 0 || len(detail.ErrorsJSON) == 0 {
		t.Fatal("expected spec_json and errors_json to be populated")
	}

	updated, err := s.RetryFailedTask(ctx, task.ResultID)
	if err != nil {
		t.Fatalf("retry failed task: %v", err)
	}
	if updated != 1 {
		t.Fatalf("expected 1 task retried, got %d", updated)
	}

	var status string
	var attempts int
	var lastError sql.NullString
	var failedAt sql.NullTime
	err = pool.QueryRow(ctx, `
		SELECT status, attempts, last_error, failed_at
		FROM task_runs
		WHERE result_id = $1
	`, task.ResultID).Scan(&status, &attempts, &lastError, &failedAt)
	if err != nil {
		t.Fatalf("read retried task: %v", err)
	}
	if status != "READY" {
		t.Fatalf("expected status READY, got %s", status)
	}
	if attempts != 0 {
		t.Fatalf("expected attempts reset to 0, got %d", attempts)
	}
	if lastError.Valid || failedAt.Valid {
		t.Fatalf("expected last_error and failed_at to be cleared, got %v %v", lastError, failedAt)
	}
}

func TestCompleteSuccessSetsLogsURI(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	specHash := "logshash" + strings.Repeat("2", 56)
	var resultID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.logs"}', 'READY', NOW())
		RETURNING result_id
	`, specHash).Scan(&resultID)
	if err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}

	task, err := s.Claim(ctx, "w-logs-1", "default", 60, 0)
	if err != nil {
		t.Fatalf("failed to claim: %v", err)
	}

	logsPath := "/tmp/reproq-test-logs.log"
	err = s.CompleteSuccess(ctx, task.ResultID, "w-logs-1", task.LeaseToken, json.RawMessage(`{"res":"ok"}`), &logsPath)
	if err != nil {
		t.Fatalf("completion failed: %v", err)
	}

	var stored sql.NullString
	err = pool.QueryRow(ctx, "SELECT logs_uri FROM task_runs WHERE result_id = $1", task.ResultID).Scan(&stored)
	if err != nil {
		t.Fatalf("failed to read logs_uri: %v", err)
	}
	if !stored.Valid || stored.String != logsPath {
		t.Fatalf("expected logs_uri %q, got %v", logsPath, stored)
	}
}

func TestReplayBySpecHash(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	specHash := "replayhash" + strings.Repeat("3", 54)
	var firstID int64
	var secondID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.replay"}', 'FAILED', NOW())
		RETURNING result_id
	`, specHash).Scan(&firstID)
	if err != nil {
		t.Fatalf("failed to insert first task: %v", err)
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.replay"}', 'SUCCESSFUL', NOW())
		RETURNING result_id
	`, specHash).Scan(&secondID)
	if err != nil {
		t.Fatalf("failed to insert second task: %v", err)
	}

	sourceID, newID, err := s.ReplayBySpecHash(ctx, specHash)
	if err != nil {
		t.Fatalf("replay by spec_hash failed: %v", err)
	}
	if sourceID != secondID {
		t.Fatalf("expected sourceID %d, got %d", secondID, sourceID)
	}
	if newID == 0 {
		t.Fatal("expected new result_id to be set")
	}

	var status string
	var storedHash string
	err = pool.QueryRow(ctx, "SELECT status, spec_hash FROM task_runs WHERE result_id = $1", newID).Scan(&status, &storedHash)
	if err != nil {
		t.Fatalf("failed to fetch replayed task: %v", err)
	}
	if status != "READY" {
		t.Fatalf("expected READY status, got %s", status)
	}
	if storedHash != specHash {
		t.Fatalf("expected spec_hash %s, got %s", specHash, storedHash)
	}

	_, _, err = s.ReplayBySpecHash(ctx, "missinghash"+strings.Repeat("4", 54))
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expected ErrNoRows for missing spec_hash, got %v", err)
	}
}

func TestPruneExpired(t *testing.T) {
	dsn := testdatabase.URL(t)

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	pool.Exec(ctx, "DELETE FROM task_runs")
	s := newTestService(t, pool)

	var expiredReadyID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, expires_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.prune"}', 'READY', NOW(), NOW() - INTERVAL '1 hour')
		RETURNING result_id
	`, "expiredready"+strings.Repeat("5", 52)).Scan(&expiredReadyID)
	if err != nil {
		t.Fatalf("failed to insert expired ready: %v", err)
	}

	var expiredSuccessID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, expires_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.prune"}', 'SUCCESSFUL', NOW(), NOW() - INTERVAL '2 hours')
		RETURNING result_id
	`, "expiredsuccess"+strings.Repeat("6", 50)).Scan(&expiredSuccessID)
	if err != nil {
		t.Fatalf("failed to insert expired successful: %v", err)
	}

	var futureID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, expires_at)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.prune"}', 'READY', NOW(), NOW() + INTERVAL '1 hour')
		RETURNING result_id
	`, "futuretask"+strings.Repeat("7", 54)).Scan(&futureID)
	if err != nil {
		t.Fatalf("failed to insert future task: %v", err)
	}

	var runningID int64
	err = pool.QueryRow(ctx, `
		INSERT INTO task_runs (spec_version,spec_hash, queue_name, spec_json, status, run_after, expires_at, leased_by, leased_until, lease_token)
		VALUES (1,$1, 'default', '{"task_path":"myapp.tasks.prune"}', 'RUNNING', NOW(), NOW() - INTERVAL '1 hour', 'w1', NOW()+INTERVAL '1 minute',gen_random_uuid())
		RETURNING result_id
	`, "runningtask"+strings.Repeat("8", 53)).Scan(&runningID)
	if err != nil {
		t.Fatalf("failed to insert running task: %v", err)
	}

	count, err := s.PruneExpired(ctx, 0, true)
	if err != nil {
		t.Fatalf("dry run prune failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 expired tasks, got %d", count)
	}

	deleted, err := s.PruneExpired(ctx, 0, false)
	if err != nil {
		t.Fatalf("prune failed: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("expected 2 tasks pruned, got %d", deleted)
	}

	var remaining int
	err = pool.QueryRow(ctx, "SELECT COUNT(*) FROM task_runs WHERE result_id IN ($1, $2)", expiredReadyID, expiredSuccessID).Scan(&remaining)
	if err != nil {
		t.Fatalf("failed to check deleted tasks: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected expired tasks to be deleted, found %d", remaining)
	}

	err = pool.QueryRow(ctx, "SELECT COUNT(*) FROM task_runs WHERE result_id IN ($1, $2)", futureID, runningID).Scan(&remaining)
	if err != nil {
		t.Fatalf("failed to check remaining tasks: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("expected future and running tasks to remain, found %d", remaining)
	}
}
