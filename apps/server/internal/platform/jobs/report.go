package jobs

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/getsentry/sentry-go"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// ExpectedError marks a failure outside the server, such as a customer's endpoint that is down. The job fails with it as with any other error, but it is not reported to Sentry.
type ExpectedError struct{ Err error }

func (e *ExpectedError) Error() string { return e.Err.Error() }

func (e *ExpectedError) Unwrap() error { return e.Err }

// failureReporter reports a job to Sentry, when it is set up, once its last attempt has failed. River calls it for every failed attempt except those of a job that was cancelled, snoozed or interrupted by a shutdown. The error may quote anything: the client's BeforeSend (telemetry.SetupSentry) reduces it to its types before it is sent.
type failureReporter struct{}

func (failureReporter) HandleError(_ context.Context, job *rivertype.JobRow, err error) *river.ErrorHandlerResult {
	var expected *ExpectedError
	if job.Attempt < job.MaxAttempts || errors.As(err, &expected) {
		return nil
	}
	hub := sentry.CurrentHub()
	if hub.Client() == nil {
		return nil
	}
	hub = hub.Clone()
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetLevel(sentry.LevelError)
		// The job id leads to the error's text and a panic's stack, in the log and on the job's row in river_job.
		scope.SetTags(map[string]string{"job": job.Kind, "queue": job.Queue, "jobId": strconv.FormatInt(job.ID, 10)})
		// Every job is captured from here, so by their stacks they would all be one issue; the kind tells them apart.
		scope.SetFingerprint([]string{"{{ default }}", job.Kind})
		hub.CaptureException(err)
	})
	return nil
}

func (r failureReporter) HandlePanic(ctx context.Context, job *rivertype.JobRow, panicVal any, _ string) *river.ErrorHandlerResult {
	err, ok := panicVal.(error)
	if !ok {
		err = fmt.Errorf("%v", panicVal)
	}
	return r.HandleError(ctx, job, err)
}
