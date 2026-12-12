package queue

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type claimSavepointTrace struct {
	calls, saves, rollbacks, releases int
}

func (trace *claimSavepointTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace.calls++
	switch data.SQL {
	case "SAVEPOINT claim_candidate":
		trace.saves++
	case "ROLLBACK TO SAVEPOINT claim_candidate":
		trace.rollbacks++
	case "RELEASE SAVEPOINT claim_candidate":
		trace.releases++
	}
	return ctx
}

func (*claimSavepointTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestClaimReusesSavepointAcrossContendedCandidates(t *testing.T) {
	ctx, fixture, _, name := ownedFencedQueue(t)
	locker, err := fixture.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Rollback(ctx)
	if _, err := locker.Exec(ctx, "SELECT pg_advisory_xact_lock(pg_catalog.hashtextextended($1,0))", "reproq:concurrency:"+name); err != nil {
		t.Fatal(err)
	}

	trace := &claimSavepointTrace{}
	config := fixture.Config()
	config.MinConns, config.MinIdleConns, config.MaxConns = 0, 0, 1
	config.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	service := newTestService(t, pool)
	for i := range 3 {
		insertFencedFixture(t, fixture, name, i, nil, &name, 1)
	}
	want := insertFencedFixture(t, fixture, name, 3, nil, nil, 0)
	for _, skipped := range []int{3, 32} {
		if skipped == 32 {
			for i := 4; i <= 32; i++ {
				insertFencedFixture(t, fixture, name, i, nil, &name, 1)
			}
			// This runnable task must stay outside the 32-candidate budget.
			insertFencedFixture(t, fixture, name, 33, nil, nil, 0)
		}
		before := acknowledgedCounter(t, claimBlocked.WithLabelValues("key_lock"))
		*trace = claimSavepointTrace{}
		start := time.Now()
		task, err := service.Claim(ctx, "contended", name, 60, 0)
		t.Logf("skipped=%d elapsed=%s SQL=%+v", skipped, time.Since(start), *trace)
		if skipped == 3 {
			if err != nil || task == nil || task.ResultID != want {
				t.Fatalf("unrelated task not claimed: %v %v", task, err)
			}
		} else if !errors.Is(err, ErrNoTasks) || task != nil {
			t.Fatalf("scan budget exceeded: %v %v", task, err)
		}
		if delta := acknowledgedCounter(t, claimBlocked.WithLabelValues("key_lock")) - before; delta != float64(skipped) {
			t.Fatalf("blocked count = %v, want %d", delta, skipped)
		}
		if trace.saves != 1 || trace.rollbacks != skipped || trace.releases != 0 {
			t.Errorf("expected one reusable savepoint and %d rollbacks, got %+v", skipped, *trace)
		}
	}
}

func waitForSQLCondition(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, arguments ...any) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var ready bool
		if err := pool.QueryRow(ctx, query, arguments...).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("owned database condition did not occur before its deadline")
}

func TestClaimRechecksExpiryAfterRateWaitRefundsTokensAndContinues(t *testing.T) {
	ctx, pool, service, name := ownedFencedQueue(t)
	expired := insertFencedFixture(t, pool, name, 0, nil, nil, 0)
	valid := insertFencedFixture(t, pool, name, 1, nil, nil, 0)
	path := fmt.Sprintf("owned.admission.task_%d", time.Now().UnixNano())
	key := "task:" + path
	if _, err := pool.Exec(ctx, "UPDATE public.task_runs SET task_path=$1,spec_json=jsonb_build_object('task_path',$1::text),priority=100,expires_at=clock_timestamp()+interval '1 second' WHERE result_id=$2", path, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO public.rate_limits(key,tokens_per_second,burst_size,current_tokens,last_refilled_at) VALUES($1,1,10,10,clock_timestamp())", key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DELETE FROM public.rate_limits WHERE key=$1", key) })
	var before string
	if err := pool.QueryRow(ctx, "SELECT to_jsonb(tr)::text FROM public.task_runs tr WHERE result_id=$1", expired).Scan(&before); err != nil {
		t.Fatal(err)
	}
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Rollback(context.Background())
	var blocker int
	if err := locker.QueryRow(ctx, "SELECT pg_backend_pid() FROM public.rate_limits WHERE key=$1 FOR UPDATE", key).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	type result struct {
		task *TaskRun
		err  error
	}
	finished := make(chan result, 1)
	go func() { task, err := service.Claim(ctx, "admission-owner", name, 60, 0); finished <- result{task, err} }()
	waitForSQLCondition(t, ctx, pool, "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND $1=ANY(pg_catalog.pg_blocking_pids(pid)))", blocker)
	waitForSQLCondition(t, ctx, pool, "SELECT expires_at<=clock_timestamp() FROM public.task_runs WHERE result_id=$1", expired)
	if err := locker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	actual := <-finished
	if actual.err != nil || actual.task == nil || actual.task.ResultID != valid {
		t.Fatalf("expired candidate executed or starved unrelated work: %+v", actual)
	}
	var after string
	var tokens float64
	if err := pool.QueryRow(ctx, "SELECT to_jsonb(tr)::text FROM public.task_runs tr WHERE result_id=$1", expired).Scan(&after); err != nil || before != after {
		t.Fatal("expired admission spent an attempt or mutated task state")
	}
	if err := pool.QueryRow(ctx, "SELECT current_tokens FROM public.rate_limits WHERE key=$1", key).Scan(&tokens); err != nil || tokens != 10 {
		t.Fatal("rejected candidate consumed a rate token")
	}
}

func TestLimitedPruneSkipsUncommittedRunningClaimAndMakesProgress(t *testing.T) {
	ctx, pool, service, name := ownedFencedQueue(t)
	claimed := insertFencedFixture(t, pool, name, 0, nil, nil, 0)
	other := insertFencedFixture(t, pool, name, 1, nil, nil, 0)
	if _, err := pool.Exec(ctx, "UPDATE public.task_runs SET expires_at=clock_timestamp()+CASE WHEN result_id=$1 THEN interval '500 milliseconds' ELSE interval '700 milliseconds' END WHERE result_id=ANY($2::bigint[])", claimed, []int64{claimed, other}); err != nil {
		t.Fatal(err)
	}
	claim, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Rollback(context.Background())
	if _, err := claim.Exec(ctx, "UPDATE public.task_runs SET status='RUNNING',leased_by='prune-owner',lease_token=gen_random_uuid(),leased_until=clock_timestamp()+interval '1 minute' WHERE result_id=$1", claimed); err != nil {
		t.Fatal(err)
	}
	waitForSQLCondition(t, ctx, pool, "SELECT bool_and(expires_at<=clock_timestamp()) FROM public.task_runs WHERE result_id=ANY($1::bigint[])", []int64{claimed, other})
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if count, err := service.PruneExpired(bounded, 1, false); err != nil || count != 1 {
		t.Fatalf("prune waited behind a claim or missed unrelated expired work: %d %v", count, err)
	}
	if err := claim.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var survives, removed bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM public.task_runs WHERE result_id=$1 AND status='RUNNING' AND lease_token IS NOT NULL),NOT EXISTS(SELECT 1 FROM public.task_runs WHERE result_id=$2)", claimed, other).Scan(&survives, &removed); err != nil || !survives || !removed {
		t.Fatal("limited prune removed a running claim or failed to prune the unrelated candidate")
	}
}
