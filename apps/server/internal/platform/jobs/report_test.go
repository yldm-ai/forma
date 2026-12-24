package jobs_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/getsentry/sentry-go"
	"github.com/riverqueue/river"

	"github.com/yldm-tech/forma/apps/server/internal/platform/config"
	"github.com/yldm-tech/forma/apps/server/internal/platform/jobs"
	"github.com/yldm-tech/forma/apps/server/internal/platform/pgtest"
	"github.com/yldm-tech/forma/apps/server/internal/platform/telemetry"
)

// failingArgs is a job that fails the way How says, with an address in its arguments and in its error.
type failingArgs struct {
	How   string `json:"how"`
	Email string `json:"email"`
}

func (failingArgs) Kind() string { return "test.failing" }

type failingWorker struct {
	river.WorkerDefaults[failingArgs]
}

func (failingWorker) Work(_ context.Context, job *river.Job[failingArgs]) error {
	err := fmt.Errorf("550 mailbox %s unavailable", job.Args.Email)
	switch job.Args.How {
	case "cancel":
		return river.JobCancel(err)
	case "expected":
		return fmt.Errorf("deliver: %w", &jobs.ExpectedError{Err: err})
	case "panic":
		panic(&panicError{err})
	default:
		return err
	}
}

type panicError struct{ error }

// TestFailedJobsReachSentry works jobs with the worker and the Sentry client the server runs, against a fake Sentry: only a last attempt that failed for the server's own reasons is reported, once per kind of error, and without the job's arguments or the error's text.
func TestFailedJobsReachSentry(t *testing.T) {
	var (
		mu     sync.Mutex
		events []string
	)
	project := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		for line := range strings.Lines(string(body)) {
			if strings.Contains(line, `"exception"`) {
				events = append(events, line)
			}
		}
	}))
	t.Cleanup(project.Close)

	cfg := testConfig(pgtest.DSN(t))
	cfg.Telemetry = config.TelemetryConfig{SentryDSN: strings.Replace(project.URL, "http://", "http://public@", 1) + "/1"}
	hub := sentry.CurrentHub()
	previous := hub.Client()
	flush := telemetry.SetupSentry(t.Context(), cfg, discard)
	t.Cleanup(func() { hub.BindClient(previous) })
	sent := func() []string {
		flush()
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(events)
	}

	pool := openPool(t, cfg)
	reg := jobs.NewRegistry(discard)
	jobs.Add(reg, failingWorker{})
	startWorker(t, cfg, pool, reg)
	inserter, err := jobs.NewInserter(pool, discard)
	if err != nil {
		t.Fatal(err)
	}
	fail := func(how string, attempts int, state string) int64 {
		t.Helper()
		res, err := inserter.Insert(t.Context(), failingArgs{How: how, Email: "jane@example.com"}, &river.InsertOpts{MaxAttempts: attempts})
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the "+how+" job's attempt to be recorded", func() bool {
			var got string
			var failures int
			if err := pool.QueryRow(t.Context(), "SELECT state, coalesce(array_length(errors, 1), 0) FROM river_job WHERE id = $1", res.Job.ID).Scan(&got, &failures); err != nil {
				t.Fatal(err)
			}
			return failures > 0 && (state == "" || got == state)
		})
		return res.Job.ID
	}

	// River's default of 25 attempts leaves this one retries for the whole test.
	fail("error", 25, "")
	fail("cancel", 1, "cancelled")
	fail("expected", 1, "discarded")
	if got := sent(); len(got) != 0 {
		t.Fatalf("a retried, a cancelled and an expected failure sent %d reports, want none:\n%s", len(got), got)
	}

	failed := fail("error", 1, "discarded")
	fail("error", 1, "discarded")
	fail("panic", 1, "discarded")
	got := sent()
	if len(got) != 2 {
		t.Fatalf("sent %d reports, want one for the two errors and one for the panic:\n%s", len(got), got)
	}
	for i, want := range [][]string{
		{`"type":"error"`, `"value":"test.failing"`, `"job":"test.failing"`, `"queue":"default"`, fmt.Sprintf(`"jobId":"%d"`, failed)},
		{`"type":"*jobs_test.panicError"`, `"value":"test.failing"`},
	} {
		for _, part := range want {
			if !strings.Contains(got[i], part) {
				t.Errorf("report %d lacks %s:\n%s", i, part, got[i])
			}
		}
		if strings.Contains(got[i], "jane") || strings.Contains(got[i], "mailbox") {
			t.Errorf("report %d holds the job's arguments or its error's text:\n%s", i, got[i])
		}
	}
}
