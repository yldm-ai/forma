// Package jobs runs background work on River, a job queue stored in PostgreSQL, so enqueuing a job can share the transaction of the change that caused it. `forma migrate` installs River's tables, `forma worker` works the jobs, and feature modules register their job kinds in a Registry.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/yldm-tech/forma/apps/server/internal/platform/config"
	"github.com/yldm-tech/forma/apps/server/internal/platform/telemetry"
)

// Retry and retention follow forma2's BullMQ defaults: three attempts with exponential backoff from five seconds, completed jobs kept for a day and failed ones for a week.
const (
	maxAttempts        = 3
	retryBase          = 5 * time.Second
	completedRetention = 24 * time.Hour
	discardedRetention = 7 * 24 * time.Hour
)

// Queues. Every job kind is registered with every queue's workers, so the queue a job lands in only decides which slots it waits for. One tenant's slow webhook endpoint, a burst of responses or a long audit fills the slots of its own queue and no other: before the split all kinds shared one first-in-first-out queue, and a backlog of pipeline and webhook jobs held back the projection delivery the authorization freshness guard waits on, failing every authorization check of every organization once a revocation sat undelivered for 60 seconds.
const (
	// QueueDefault takes every job that names no queue: the response pipeline, emails, digests, cleanups and sweeps. It also still works any kind, so a job queued here by an earlier release is not stranded.
	QueueDefault = river.QueueDefault
	// QueueWebhooks takes the jobs that wait on endpoints outside forma: webhook deliveries and workflow runs.
	QueueWebhooks = "webhooks"
	// QueueAuthz takes the SpiceDB projection delivery and the reconciliation audit.
	QueueAuthz = "authz"
)

// authzMaxWorkers gives each of the authz queue's two kinds a slot of its own. Both are periodic singletons, so this is never more than ran at once before; a single slot would let an audit, which may run for up to an hour, hold back the five-second delivery the freshness guard depends on.
const authzMaxWorkers = 2

// queues sizes each queue. WORKER_CONCURRENCY applies to the default and the webhooks queue each, so a worker runs up to twice that many jobs plus the authz and ai queues' two each.
func queues(concurrency int) map[string]river.QueueConfig {
	return map[string]river.QueueConfig{
		QueueDefault:  {MaxWorkers: concurrency},
		QueueWebhooks: {MaxWorkers: concurrency},
		QueueAuthz:    {MaxWorkers: authzMaxWorkers},
		QueueAI:       {MaxWorkers: aiMaxWorkers},
	}
}

// QueueAI takes the jobs that wait on the AI provider, the open-text summaries: a generation can take minutes, so it gets slots of its own and never holds back the response pipeline, emails or authorization behind it.
const QueueAI = "ai"

// aiMaxWorkers is how many AI generations one worker runs at once. Each one sends up to five requests to the provider, so a burst of summaries waits in its queue rather than spending the organization's provider quota all at once.
const aiMaxWorkers = 2

// Migrate installs or upgrades River's own tables (river_job, river_queue, ...). It runs after the goose migrations in `forma migrate`; River versions its schema itself, so these tables are not in apps/server/migrations.
func Migrate(ctx context.Context, databaseURL string, log *slog.Logger) error {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("open job queue migration connection: %w", err)
	}
	defer pool.Close()

	migrator, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{Logger: log})
	if err != nil {
		return fmt.Errorf("load job queue migrations: %w", err)
	}
	res, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	if err != nil {
		return fmt.Errorf("apply job queue migrations: %w", err)
	}
	for _, v := range res.Versions {
		log.InfoContext(ctx, "job queue migration applied", "version", v.Version, "name", v.Name, "duration", v.Duration)
	}
	if len(res.Versions) == 0 {
		log.InfoContext(ctx, "job queue schema is up to date")
	}
	return nil
}

// OpenPool opens the pgx pool River runs on and checks it with a ping. The returned cleanup closes it.
func OpenPool(ctx context.Context, cfg config.Config) (*pgxpool.Pool, func(), error) {
	pcfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	pcfg.MaxConns = int32(min(cfg.DatabaseMaxOpenConns, 1<<30)) //nolint:gosec // bounded above
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, nil, fmt.Errorf("open job queue pool: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("ping database: %w", err)
	}
	stopObserving, err := telemetry.ObservePgxPool("jobs", pool)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return pool, func() { stopObserving(); pool.Close() }, nil
}

// Registry collects the job kinds and periodic jobs a worker runs. It starts with the platform's own system.test-log job; feature modules add theirs in app.NewJobRegistry.
type Registry struct {
	workers  *river.Workers
	periodic []*river.PeriodicJob
}

func NewRegistry(log *slog.Logger) *Registry {
	r := &Registry{workers: river.NewWorkers()}
	Add(r, &TestLogWorker{log: log})
	return r
}

// Add registers the worker for one job kind. Registering a kind twice panics at startup, which is where a wiring mistake should surface.
func Add[T river.JobArgs](r *Registry, w river.Worker[T]) {
	river.AddWorker(r.workers, w)
}

// AddPeriodic schedules a recurring job; its kind must also be registered with Add.
func (r *Registry) AddPeriodic(job *river.PeriodicJob) {
	r.periodic = append(r.periodic, job)
}

// NewInserter returns a client that only enqueues: what `forma serve` and other non-worker processes use. Use InsertTx to enqueue inside the transaction of the change that caused the job.
func NewInserter(pool *pgxpool.Pool, log *slog.Logger) (*river.Client[pgx.Tx], error) {
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Logger: log, MaxAttempts: maxAttempts})
	if err != nil {
		return nil, fmt.Errorf("create job inserter: %w", err)
	}
	return client, nil
}

// Worker works jobs until its context is cancelled.
type Worker struct {
	client          *river.Client[pgx.Tx]
	shutdownTimeout time.Duration
	log             *slog.Logger
}

// Concurrency is how many jobs each of the worker's default and webhooks queues runs at once: WORKER_CONCURRENCY, or DefaultWorkerConcurrency when it is 0. The webhook breaker sizes its per-webhook slots from it, since deliveries run on the webhooks queue.
func Concurrency(cfg config.Config) int {
	if cfg.WorkerConcurrency == 0 {
		return config.DefaultWorkerConcurrency()
	}
	return cfg.WorkerConcurrency
}

func NewWorker(cfg config.Config, pool *pgxpool.Pool, reg *Registry, log *slog.Logger) (*Worker, error) {
	concurrency := Concurrency(cfg)
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Logger:                      log,
		Workers:                     reg.workers,
		PeriodicJobs:                reg.periodic,
		Queues:                      queues(concurrency),
		MaxAttempts:                 maxAttempts,
		RetryPolicy:                 exponentialRetry{},
		Middleware:                  []rivertype.Middleware{&metricsMiddleware{metrics: defaultJobMetrics()}},
		ErrorHandler:                failureReporter{},
		CompletedJobRetentionPeriod: completedRetention,
		DiscardedJobRetentionPeriod: discardedRetention,
		// A job of a kind this binary has no worker for stays queued for one that has, instead of failing an attempt here: a newer release's jobs seen by an older pod during a rolling deploy or after a rollback would otherwise be discarded within minutes on this client's backoff.
		FetchOnlyKnownKinds: true,
		// On shutdown, running jobs get the same grace period as in-flight HTTP requests before their contexts are cancelled.
		SoftStopTimeout: cfg.ShutdownTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("create job worker: %w", err)
	}
	return &Worker{client: client, shutdownTimeout: cfg.ShutdownTimeout, log: log}, nil
}

// Run works jobs until ctx is cancelled, then stops taking new ones and gives running jobs the shutdown timeout to finish before cancelling them.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("start job worker: %w", err)
	}
	w.log.InfoContext(ctx, "job worker started")
	<-ctx.Done()

	w.log.Info("job worker shutting down", "timeout", w.shutdownTimeout)
	// The soft stop escalates to cancelling job contexts after SoftStopTimeout; the extra margin lets cancelled jobs return.
	stopCtx, cancel := context.WithTimeout(context.Background(), w.shutdownTimeout+10*time.Second)
	defer cancel()
	if err := w.client.Stop(stopCtx); err != nil {
		return fmt.Errorf("stop job worker: %w", err)
	}
	return nil
}

// exponentialRetry waits 5 s, 10 s, 20 s, ... after successive failures, BullMQ's exponential backoff with forma2's base delay.
type exponentialRetry struct{}

func (exponentialRetry) NextRetry(job *rivertype.JobRow) time.Time {
	attempt := max(job.Attempt, 1)
	return time.Now().UTC().Add(retryBase << min(attempt-1, 20))
}

// TestLogArgs is forma2's system.test-log job: a smoke test that proves a worker is consuming the queue, optionally failing on purpose to exercise retries.
type TestLogArgs struct {
	Message    string         `json:"message"`
	ShouldFail bool           `json:"shouldFail,omitempty"`
	Context    map[string]any `json:"context,omitempty"`
}

func (TestLogArgs) Kind() string { return "system.test-log" }

type TestLogWorker struct {
	river.WorkerDefaults[TestLogArgs]
	log *slog.Logger
}

// errTestLogFailed is the deliberate failure of a test-log job with ShouldFail set.
var errTestLogFailed = errors.New("test log job failed intentionally")

func (w *TestLogWorker) Work(ctx context.Context, job *river.Job[TestLogArgs]) error {
	if job.Args.Message == "" {
		return river.JobCancel(errors.New("test log job needs a message"))
	}
	w.log.DebugContext(ctx, job.Args.Message, "attempt", job.Attempt, "context", job.Args.Context, "job_id", job.ID, "job_kind", job.Kind, "queue", job.Queue)
	if job.Args.ShouldFail {
		return fmt.Errorf("%w: %s", errTestLogFailed, job.Args.Message)
	}
	return nil
}
