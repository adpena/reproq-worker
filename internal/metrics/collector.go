package metrics

import (
	"context"
	"log/slog"
	"runtime"
	"time"

	"reproq-worker/internal/runner"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	defaultInterval = 5 * time.Second
	queryTimeout    = 10 * time.Second
)

var (
	queueDepthGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_queue_depth",
		Help: "Number of queued tasks (READY/WAITING).",
	})
	tasksRunningGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_tasks_running",
		Help: "Number of running tasks.",
	})
	workerCountGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_workers",
		Help: "Number of registered workers.",
	})
	concurrencyInUseGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_concurrency_in_use",
		Help: "Number of concurrency slots currently in use.",
	})
	concurrencyLimitGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_concurrency_limit",
		Help: "Total concurrency capacity across workers.",
	})
	pausedQueuesGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_queues_paused",
		Help: "Number of paused queues.",
	})
	concurrencyBlockedGauge = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "reproq_concurrency_blocked_tasks",
		Help: "Number of READY tasks blocked by concurrency limits.",
	})
)

func StartCollector(ctx context.Context, pool *pgxpool.Pool, interval time.Duration, logger *slog.Logger) {
	if interval <= 0 {
		interval = defaultInterval
	}
	go func() {
		var poolWaits int64
		for {
			start := time.Now()
			if err := collectTaskMetrics(ctx, pool); err != nil {
				logWarn(logger, "Queue metrics collection failed", err)
			}
			if err := collectWorkerMetrics(ctx, pool); err != nil {
				logWarn(logger, "Worker metrics collection failed", err)
			}
			if err := collectQueueControlMetrics(ctx, pool); err != nil {
				logWarn(logger, "Queue control metrics collection failed", err)
			}
			if err := collectConcurrencyBlockedMetrics(ctx, pool); err != nil {
				logWarn(logger, "Concurrency metrics collection failed", err)
			}
			collectSystemMetrics()
			poolWaits = collectPoolMetrics(pool, poolWaits)

			wait := interval - time.Since(start)
			if wait < 0 {
				wait = 0
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
}

func collectSystemMetrics() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	runner.WorkerMemUsage.Set(float64(m.HeapAlloc)) // Heap allocation (RSS via logs on Linux).
}

func collectPoolMetrics(pool *pgxpool.Pool, previousWaits int64) int64 {
	if pool == nil {
		return previousWaits
	}
	stat := pool.Stat()
	runner.DBPoolConnectionsInUse.Set(float64(stat.AcquiredConns()))
	waits := stat.EmptyAcquireCount()
	runner.DBPoolWaitCount.Add(float64(waits - previousWaits))
	return waits
}

func collectTaskMetrics(ctx context.Context, pool *pgxpool.Pool) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	rows, err := pool.Query(queryCtx, `
		SELECT status, COUNT(*)
		FROM task_runs
		WHERE status IN ('READY', 'WAITING', 'WAITING_CALLBACK', 'RUNNING')
		GROUP BY status
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	var ready int64
	var waiting int64
	var waitingCallback int64
	var running int64

	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return err
		}
		switch status {
		case "READY":
			ready = count
		case "WAITING":
			waiting = count
		case "WAITING_CALLBACK":
			waitingCallback = count
		case "RUNNING":
			running = count
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	queueDepthGauge.Set(float64(ready + waiting + waitingCallback))
	tasksRunningGauge.Set(float64(running))
	concurrencyInUseGauge.Set(float64(running))
	return nil
}

func collectWorkerMetrics(ctx context.Context, pool *pgxpool.Pool) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var workers int64
	var concurrency int64
	if err := pool.QueryRow(queryCtx, `
		SELECT COUNT(*), COALESCE(SUM(concurrency), 0)
		FROM reproq_workers
	`).Scan(&workers, &concurrency); err != nil {
		return err
	}

	workerCountGauge.Set(float64(workers))
	concurrencyLimitGauge.Set(float64(concurrency))
	return nil
}

func collectQueueControlMetrics(ctx context.Context, pool *pgxpool.Pool) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var paused int64
	if err := pool.QueryRow(queryCtx, `
		SELECT COUNT(*)
		FROM reproq_queue_controls
		WHERE paused = TRUE
	`).Scan(&paused); err != nil {
		return err
	}

	pausedQueuesGauge.Set(float64(paused))
	return nil
}

func collectConcurrencyBlockedMetrics(ctx context.Context, pool *pgxpool.Pool) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var blocked int64
	if err := pool.QueryRow(queryCtx, `
		WITH running AS (
			SELECT concurrency_key, COUNT(*) AS running_count
			FROM task_runs
			WHERE status = 'RUNNING' AND concurrency_key IS NOT NULL
			GROUP BY concurrency_key
		)
		SELECT COUNT(*)
		FROM task_runs tr
		JOIN running r ON r.concurrency_key = tr.concurrency_key
		WHERE tr.status = 'READY'
		  AND tr.concurrency_limit > 0
		  AND r.running_count >= tr.concurrency_limit
	`).Scan(&blocked); err != nil {
		return err
	}

	concurrencyBlockedGauge.Set(float64(blocked))
	return nil
}

func logWarn(logger *slog.Logger, message string, err error) {
	if logger == nil || err == nil {
		return
	}
	logger.Warn(message, "error", err)
}
