package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getsentry/sentry-go"

	"github.com/yldm-tech/forma/apps/server/internal/platform/buildinfo"
	"github.com/yldm-tech/forma/apps/server/internal/platform/config"
)

// sentryFlushTimeout bounds how long shutdown waits for queued error reports.
const sentryFlushTimeout = 5 * time.Second

// sentryReportInterval is how long a process keeps quiet about a kind of error after reporting it, so an outage does not use up the project's quota. The log has every one.
const sentryReportInterval = 5 * time.Minute

// SetupSentry installs the global Sentry client when SENTRY_DSN is set, with forma2's settings: no tracing (OpenTelemetry owns it), no default PII, no client reports, the release version and SENTRY_ENVIRONMENT. Every event is scrubbed (scrubSentryEvent) and the same kind of error is sent once per sentryReportInterval (reportThrottle). The returned function flushes queued events; call it before the process exits.
func SetupSentry(ctx context.Context, cfg config.Config, log *slog.Logger) func() {
	if cfg.Telemetry.SentryDSN == "" {
		log.WarnContext(ctx, "Sentry DSN not found, Sentry will be disabled on the server")
		return func() {}
	}
	if err := sentry.Init(sentryOptions(cfg.Telemetry)); err != nil {
		log.ErrorContext(ctx, "Sentry could not be initialized, Sentry will be disabled on the server", "err", err)
		return func() {}
	}
	log.InfoContext(ctx, "Sentry DSN found, enabling Sentry on the server")
	return func() { sentry.Flush(sentryFlushTimeout) }
}

func sentryOptions(cfg config.TelemetryConfig) sentry.ClientOptions {
	release := ""
	if buildinfo.Released() {
		release = buildinfo.Version
	}
	off := &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff}
	return sentry.ClientOptions{
		Dsn:                  cfg.SentryDSN,
		Release:              release,
		Environment:          cfg.SentryEnvironment,
		TracesSampleRate:     0,
		DisableClientReports: true,
		MaxBreadcrumbs:       -1,
		// The SDK would otherwise send the machine's or the pod's name.
		ServerName: "forma",
		// The default integrations add the machine, the module list, source lines and the SENTRY_TAGS_* environment.
		Integrations: func([]sentry.Integration) []sentry.Integration { return nil },
		// forma2's sendDefaultPii: false, as the SDK now spells it: no user, cookies, headers, bodies or query parameters are collected.
		DataCollection: &sentry.DataCollection{
			UserInfo:    sentry.Set(false),
			Cookies:     off,
			HTTPHeaders: &sentry.HeaderCollectionConfig{Request: off, Response: off},
			HTTPBodies:  []sentry.BodyType{},
			QueryParams: off,
		},
		BeforeSend: (&reportThrottle{sent: map[string]time.Time{}}).beforeSend,
	}
}

// reportThrottle is the client's BeforeSend: it scrubs an event and drops it when the same kind of error was reported less than sentryReportInterval ago. A kind is the route pattern or the job, the error's Go types and its SQLSTATE; all three come from the code, so there are few of them.
type reportThrottle struct {
	mu   sync.Mutex
	sent map[string]time.Time
}

func (t *reportThrottle) beforeSend(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
	event = scrubSentryEvent(event, hint)
	kind := []string{event.Tags["path"], event.Tags["job"], sqlState(originalError(hint))}
	for _, e := range event.Exception {
		kind = append(kind, e.Type)
	}
	key, now := strings.Join(kind, "\n"), time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.sent[key]; ok && now.Sub(last) < sentryReportInterval {
		return nil
	}
	t.sent[key] = now
	return event
}

func originalError(hint *sentry.EventHint) error {
	if hint == nil {
		return nil
	}
	return hint.OriginalException
}

// requestIDShape is what a request id may look like in a report. The server's own ids fit; an inbound X-Request-Id is the caller's text, which could be an email address.
var requestIDShape = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// scrubSentryEvent reduces an event to what the code says about a failure. It drops what must never leave the deployment: the request (its URL, query, headers, cookies and body can hold tokens and answers), the user, breadcrumbs, contexts and every error's text, which can quote an answer, an email address or a token (PostgreSQL names the value it could not read, a mail server the recipient it refused). What is left is the Go types of the error, the stack, and the tags the reporter sets: the API version, the route pattern, the method, the status and the request id, or the job's kind, queue and id. The log has the error's text under the same id.
func scrubSentryEvent(event *sentry.Event, hint *sentry.EventHint) *sentry.Event {
	event.Request = nil
	event.User = sentry.User{}
	event.Breadcrumbs = nil
	event.Contexts = nil
	event.Attachments = nil
	event.Message = ""
	if !requestIDShape.MatchString(event.Tags["correlationId"]) {
		delete(event.Tags, "correlationId")
	}
	if n := len(event.Exception); n > 0 {
		// The outermost error comes last and carries the stack.
		outer := event.Exception[n-1]
		detail := []string{event.Tags["method"], event.Tags["path"], event.Tags["job"], errorCode(originalError(hint))}
		event.Exception = []sentry.Exception{{
			Type:       errorTypes(event.Exception),
			Value:      strings.Join(slices.DeleteFunc(detail, func(s string) bool { return s == "" }), " "),
			Stacktrace: outer.Stacktrace,
		}}
	}
	return event
}

// errorTypes are the Go types of a chain of errors, outermost first, without the wrappers of fmt and errors that say nothing; "error" when there is no other.
func errorTypes(chain []sentry.Exception) string {
	var types []string
	for _, e := range slices.Backward(chain) {
		if !strings.HasPrefix(e.Type, "*fmt.") && !strings.HasPrefix(e.Type, "*errors.") {
			types = append(types, e.Type)
		}
	}
	if len(types) == 0 {
		return "error"
	}
	return strings.Join(types, ": ")
}

// errorCode is what else can be told of an error without its text: the SQLSTATE of a PostgreSQL error, or the words of one of the Go runtime's own errors (an index out of range, a nil dereference), which hold only types and numbers.
func errorCode(err error) string {
	if state := sqlState(err); state != "" {
		return "SQLSTATE " + state
	}
	var fault runtime.Error
	if errors.As(err, &fault) {
		return fault.Error()
	}
	return ""
}

// sqlState is the SQLSTATE of a PostgreSQL error, or "".
func sqlState(err error) string {
	var sql interface{ SQLState() string }
	if errors.As(err, &sql) {
		return sql.SQLState()
	}
	return ""
}
