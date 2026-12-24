package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/yldm-tech/forma/apps/server/internal/platform/config"
	"github.com/yldm-tech/forma/apps/server/internal/platform/httpserver"
)

func discardLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestSetupDoesNothingWithoutAnExporter(t *testing.T) {
	tel := setup(t.Context(), config.TelemetryConfig{ServiceName: "forma", PrometheusPort: 9464, TracesSampler: "always_on"}, discardLog(), "127.0.0.1:0")
	if tel.meterProvider != nil || tel.tracerProvider != nil || tel.metricsServer != nil {
		t.Fatalf("telemetry started without PROMETHEUS_ENABLED or an OTLP endpoint: %+v", tel)
	}
	tel.Shutdown(t.Context())
}

func TestSamplerSelection(t *testing.T) {
	for _, tc := range []struct {
		name, arg, wantName, wantDescription string
	}{
		{"always_on", "", "always_on", "AlwaysOnSampler"},
		{"always_off", "", "always_off", "AlwaysOffSampler"},
		{"traceidratio", "0.25", "traceidratio", "TraceIDRatioBased{0.25}"},
		{"traceidratio", "", "traceidratio", "TraceIDRatioBased{1}"},
		{"traceidratio", "NaN", "traceidratio", "TraceIDRatioBased{1}"},
		{"traceidratio", "not a number", "traceidratio", "TraceIDRatioBased{1}"},
		{"parentbased_traceidratio", "0.5", "parentbased_traceidratio", "ParentBased{root:TraceIDRatioBased{0.5}"},
		{"parentbased_always_on", "", "parentbased_always_on", "ParentBased{root:AlwaysOnSampler"},
		{"parentbased_always_off", "", "parentbased_always_off", "ParentBased{root:AlwaysOffSampler"},
		{"jaeger_remote", "", "always_on", "AlwaysOnSampler"},
	} {
		sampler, name := newSampler(tc.name, tc.arg, discardLog())
		if name != tc.wantName || !strings.HasPrefix(sampler.Description(), tc.wantDescription) {
			t.Errorf("newSampler(%q, %q) = %s (%s), want %s (%s...)", tc.name, tc.arg, sampler.Description(), name, tc.wantDescription, tc.wantName)
		}
	}
}

// TestPrometheusServesForma2SeriesNames scrapes the Prometheus listener: the instruments keep forma2's names (no unit appended twice), histograms use their declared buckets, and the Go runtime collector sits beside them.
func TestPrometheusServesForma2SeriesNames(t *testing.T) {
	tel := setup(t.Context(), config.TelemetryConfig{ServiceName: "forma", PrometheusEnabled: true, PrometheusPort: 9464, TracesSampler: "always_on"}, discardLog(), "127.0.0.1:0")
	t.Cleanup(func() { tel.Shutdown(context.Background()) })
	if tel.meterProvider == nil || tel.metricsServer == nil {
		t.Fatal("PROMETHEUS_ENABLED=1 did not start the metrics listener")
	}
	if tel.tracerProvider != nil {
		t.Error("a tracer provider was created without an OTLP endpoint")
	}
	meter := tel.meterProvider.Meter("forma.jobs")
	counter, _ := meter.Int64Counter("forma_jobs_processed_total")
	counter.Add(t.Context(), 2, metric.WithAttributes(attribute.String("job_name", "system.test-log"), attribute.String("status", "completed")))
	histogram, _ := meter.Float64Histogram("forma_jobs_duration_seconds", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.05, 0.1))
	histogram.Record(t.Context(), 0.07)

	res, err := http.Get("http://" + tel.metricsServer.Addr + "/metrics")
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	text := string(body)
	for _, want := range []string{
		`forma_jobs_processed_total{job_name="system.test-log",otel_scope_name="forma.jobs"`,
		`forma_jobs_duration_seconds_bucket{otel_scope_name="forma.jobs"`,
		`le="0.05"`,
		"go_goroutines",
		`target_info{deployment_environment="production"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("scrape lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "_seconds_seconds") || strings.Contains(text, "_total_total") {
		t.Errorf("a unit or counter suffix was appended twice:\n%s", text)
	}
}

// TestHTTPSpansCarryNoTokensOrAddresses runs a request through the tracing middleware into the scrubbing exporter: the span is named after the route and keeps it, and nothing from the raw path, the query, the client address or the error message is exported.
func TestHTTPSpansCarryNoTokensOrAddresses(t *testing.T) {
	exported := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(scrubbingExporter{exported}))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Middleware("forma"))
	r.GET("/c/:token", func(c *gin.Context) {
		_ = c.Error(errors.New("contact jane@example.com not found"))
		c.Status(http.StatusInternalServerError)
	})
	r.GET("/health", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/api/v2/health", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/c/secret-token?answer=my-private-answer", nil)
	req.RemoteAddr = "203.0.113.7:51234"
	r.ServeHTTP(httptest.NewRecorder(), req)
	for _, probe := range []string{"/health", "/api/v2/health"} {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, probe, nil))
	}

	spans := exported.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans, want only the survey link's (the probes are not traced)", len(spans))
	}
	span := spans[0]
	if span.Name != "GET /c/:token" {
		t.Errorf("span name = %q, want the method and the route pattern", span.Name)
	}
	if span.Status.Code != codes.Error || span.Status.Description != "" {
		t.Errorf("status = %+v, want an error without its message", span.Status)
	}
	route := false
	for _, a := range span.Attributes {
		v := a.Value.String()
		if strings.Contains(v, "secret-token") || strings.Contains(v, "my-private-answer") || strings.Contains(v, "203.0.113.7") || strings.Contains(v, "jane@example.com") {
			t.Errorf("attribute %s = %q leaks the path, query, client address or error", a.Key, v)
		}
		if a.Key == "http.route" && v == "/c/:token" {
			route = true
		}
	}
	if !route {
		t.Errorf("http.route missing from %v", span.Attributes)
	}
}

func TestPoolMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	db, err := sql.Open("pgx", "postgres://forma@127.0.0.1:1/forma")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(7)
	stop, err := observePool(provider, "main", func() poolStats {
		s := db.Stats()
		return poolStats{idle: int64(s.Idle), inUse: int64(s.InUse), max: int64(s.MaxOpenConnections), waits: s.WaitCount, waited: s.WaitDuration.Seconds()}
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(t.Context(), "postgres://forma@127.0.0.1:1/forma?pool_max_conns=3")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	stopJobs, err := observePool(provider, "jobs", func() poolStats {
		s := pool.Stat()
		return poolStats{max: int64(s.MaxConns())}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stopJobs()

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == "forma_db_pool_max_connections" {
				for _, dp := range g.DataPoints {
					name, _ := dp.Attributes.Value("pool")
					got[name.AsString()] = dp.Value
				}
			}
		}
	}
	if got["main"] != 7 || got["jobs"] != 3 {
		t.Errorf("forma_db_pool_max_connections = %v, want main 7 and jobs 3", got)
	}

	stop()
	rm = metricdata.ResourceMetrics{}
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == "forma_db_pool_max_connections" {
				for _, dp := range g.DataPoints {
					if name, _ := dp.Attributes.Value("pool"); name.AsString() == "main" {
						t.Error("the main pool is still observed after its reporting was stopped")
					}
				}
			}
		}
	}
}

// sentryProject is a fake Sentry the process's hub reports to with the server's own options, through the SDK's real transport. raw is everything it was sent, as it was on the wire.
func sentryProject(t *testing.T) (raw func() string, events func() []sentryEvent) {
	t.Helper()
	var (
		mu   sync.Mutex
		wire strings.Builder
	)
	project := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		wire.Write(body)
		wire.WriteByte('\n')
	}))
	t.Cleanup(project.Close)

	opts := sentryOptions(config.TelemetryConfig{SentryDSN: strings.Replace(project.URL, "http://", "http://public@", 1) + "/1", SentryEnvironment: "staging"})
	opts.Transport = sentry.NewHTTPSyncTransport()
	client, err := sentry.NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	hub := sentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	raw = func() string {
		mu.Lock()
		defer mu.Unlock()
		return wire.String()
	}
	return raw, func() []sentryEvent {
		var out []sentryEvent
		for line := range strings.Lines(raw()) {
			if !strings.Contains(line, `"exception"`) {
				continue
			}
			var e sentryEvent
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Fatalf("event %s: %v", line, err)
			}
			out = append(out, e)
		}
		return out
	}
}

type sentryEvent struct {
	Environment string            `json:"environment"`
	ServerName  string            `json:"server_name"`
	Tags        map[string]string `json:"tags"`
	Exception   []struct {
		Type       string `json:"type"`
		Value      string `json:"value"`
		Stacktrace struct {
			Frames []struct {
				Function string `json:"function"`
			} `json:"frames"`
		} `json:"stacktrace"`
	} `json:"exception"`
}

// TestSentryReportsHoldNoPersonalData fails requests in the ways the server fails, with an answer, an address and tokens planted in the request, its request id and the errors' text, and reads what Sentry is sent: none of it, and still enough to find the failure.
func TestSentryReportsHoldNoPersonalData(t *testing.T) {
	raw, events := sentryProject(t)
	r := httpserver.NewEngine(config.Config{}, discardLog())
	r.POST("/api/v1/client/:environmentId/responses", func(c *gin.Context) {
		_ = c.Error(fmt.Errorf("save the answer my-private-answer: %w", &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input syntax for type uuid: "my-private-answer"`, Detail: "jane@example.com"}))
		c.Status(http.StatusInternalServerError)
	})
	r.POST("/invite", func(c *gin.Context) {
		_ = c.Error(errors.Join(errors.New("550 mailbox jane@example.com unavailable"), &url.Error{Op: "Post", URL: "https://mail.example.com/?token=secret-token", Err: io.ErrUnexpectedEOF}))
		c.Status(http.StatusInternalServerError)
	})
	r.POST("/c/:token", func(*gin.Context) { panic("cannot render my-private-answer") })
	r.POST("/s/:surveyId", func(*gin.Context) {
		_ = strings.Fields("")[0]
	})

	paths := []string{"/api/v1/client/secret-environment/responses", "/invite", "/c/secret-token", "/s/secret-survey"}
	for i, path := range paths {
		req := httptest.NewRequest(http.MethodPost, path+"?email=jane@example.com", strings.NewReader(`{"answer":"my-private-answer"}`))
		req.RemoteAddr = "203.0.113.7:51234"
		req.Header.Set("Authorization", "Bearer secret-token")
		req.Header.Set("Cookie", "session=secret-session")
		req.Header.Set("User-Agent", "JaneBrowser")
		req.Header.Set("X-Request-Id", []string{"req-1", "jane@example.com", "req-3", "req-4"}[i])
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	hostname, _ := os.Hostname()
	for _, planted := range []string{"private", "jane", "secret", "203.0.113.7", "JaneBrowser", "mailbox", hostname} {
		if planted != "" && strings.Contains(raw(), planted) {
			t.Errorf("Sentry was sent %q:\n%s", planted, raw())
		}
	}
	got := events()
	if len(got) != len(paths) {
		t.Fatalf("sent %d events, want %d", len(got), len(paths))
	}
	for i, want := range []struct{ errorType, value, requestID string }{
		{"*pgconn.PgError", "POST /api/v1/client/:environmentId/responses SQLSTATE 22P02", "req-1"},
		{"*url.Error", "POST /invite", ""},
		{"error", "POST /c/:token", "req-3"},
		{"runtime.boundsError", "POST /s/:surveyId runtime error: index out of range [0] with length 0", "req-4"},
	} {
		e := got[i]
		if len(e.Exception) != 1 || e.Exception[0].Type != want.errorType || e.Exception[0].Value != want.value {
			t.Errorf("event %d exception = %+v, want %s: %s", i, e.Exception, want.errorType, want.value)
			continue
		}
		if len(e.Exception[0].Stacktrace.Frames) == 0 {
			t.Errorf("event %d has no stack", i)
		}
		if e.Tags["correlationId"] != want.requestID || e.Tags["status"] != "500" {
			t.Errorf("event %d tags = %v, want request id %q and status 500", i, e.Tags, want.requestID)
		}
		if e.Environment != "staging" || e.ServerName != "forma" {
			t.Errorf("event %d environment %q, server name %q", i, e.Environment, e.ServerName)
		}
	}
}

// TestSentryEventsAreScrubbed: whatever a later change or a new version of the SDK puts on an event, the client's options drop it.
func TestSentryEventsAreScrubbed(t *testing.T) {
	opts := sentryOptions(config.TelemetryConfig{SentryDSN: "https://public@o0.ingest.sentry.io/1", SentryEnvironment: "staging"})
	if dc := opts.DataCollection; dc == nil || dc.UserInfo.Or(true) || dc.Cookies.Mode != sentry.CollectionOff || len(dc.HTTPBodies) != 0 || opts.TracesSampleRate != 0 || !opts.DisableClientReports || opts.Release != "" {
		t.Errorf("options = %+v, want no default PII, no tracing, no client reports and no release on a development build", opts)
	}
	e := opts.BeforeSend(&sentry.Event{
		Message:     "jane@example.com",
		User:        sentry.User{Email: "jane@example.com", IPAddress: "203.0.113.7"},
		Request:     &sentry.Request{URL: "https://forma.example.com/c/secret-token"},
		Breadcrumbs: []*sentry.Breadcrumb{{Message: "my-private-answer"}},
		Contexts:    map[string]sentry.Context{"answer": {"value": "my-private-answer"}},
		Attachments: []*sentry.Attachment{{Filename: "answers.csv"}},
		Exception:   []sentry.Exception{{Type: "*mail.Error", Value: "jane@example.com"}, {Type: "*fmt.wrapError", Value: "send to jane@example.com"}},
	}, nil)
	if e.Message != "" || !e.User.IsEmpty() || e.Request != nil || e.Breadcrumbs != nil || e.Contexts != nil || e.Attachments != nil {
		t.Errorf("event kept personal data: %+v", e)
	}
	if len(e.Exception) != 1 || e.Exception[0].Type != "*mail.Error" || e.Exception[0].Value != "" {
		t.Errorf("exception = %+v, want the error's type alone", e.Exception)
	}
}

// TestSentryReportsAKindOfErrorOncePerInterval: an outage that fails every request sends one report per route and kind of error every five minutes, whatever else differs between the requests.
func TestSentryReportsAKindOfErrorOncePerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		send := sentryOptions(config.TelemetryConfig{}).BeforeSend
		reported := func(tags map[string]string, err error) bool {
			e := sentry.NewEvent()
			e.Tags = maps.Clone(tags)
			e.SetException(err, 10)
			return send(e, &sentry.EventHint{OriginalException: err}) != nil
		}
		surveys := map[string]string{"path": "/api/v3/surveys", "correlationId": "req-1"}
		refused := func(text string) error { return fmt.Errorf("%s: %w", text, &pgconn.PgError{Code: "53300"}) }

		if !reported(surveys, refused("first")) {
			t.Fatal("the first error was not reported")
		}
		time.Sleep(sentryReportInterval - time.Second)
		if reported(map[string]string{"path": "/api/v3/surveys", "correlationId": "req-2"}, refused("second")) {
			t.Error("the same kind of error was reported again within the interval")
		}
		for name, other := range map[string]struct {
			tags map[string]string
			err  error
		}{
			"route":      {map[string]string{"path": "/api/v3/responses"}, refused("first")},
			"job":        {map[string]string{"job": "webhook.deliver"}, refused("first")},
			"SQLSTATE":   {surveys, fmt.Errorf("first: %w", &pgconn.PgError{Code: "57014"})},
			"error type": {surveys, io.ErrUnexpectedEOF},
		} {
			if !reported(other.tags, other.err) {
				t.Errorf("an error of another %s was not reported", name)
			}
		}
		// The interval runs from the last report, not from the last error.
		time.Sleep(time.Second)
		if !reported(surveys, refused("third")) {
			t.Error("the error was not reported again after the interval")
		}
	})
}

// collectHTTPDurations runs requests through an engine built as the server builds it, with the middleware recording into a manual reader, and returns the data points of http.server.request.duration.
func collectHTTPDurations(t *testing.T, register func(*gin.Engine), requests ...*http.Request) []metricdata.HistogramDataPoint[float64] {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := newMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	previous := otel.GetMeterProvider()
	otel.SetMeterProvider(provider)
	t.Cleanup(func() { otel.SetMeterProvider(previous) })

	r := httpserver.NewEngine(config.Config{}, discardLog(), Middleware("forma"))
	register(r)
	for _, req := range requests {
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "http.server.request.duration" {
				return m.Data.(metricdata.Histogram[float64]).DataPoints
			}
		}
	}
	return nil
}

// The port otelgin reads from the Host header never becomes a label, so a client cannot mint a series per port and push the real ones into the overflow set.
func TestHTTPMetricsIgnoreTheHostPort(t *testing.T) {
	var requests []*http.Request
	for _, host := range []string{"x:1", "x:2", "x:3", "forma.example.com"} {
		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		req.Host = host
		requests = append(requests, req)
	}
	points := collectHTTPDurations(t, func(r *gin.Engine) { r.GET("/ok", func(c *gin.Context) { c.Status(http.StatusOK) }) }, requests...)
	if len(points) != 1 || points[0].Count != 4 {
		t.Fatalf("data points = %+v, want one series for the route", points)
	}
	for _, key := range []attribute.Key{"server.port", "server.address"} {
		if _, found := points[0].Attributes.Value(key); found {
			t.Errorf("%s is a label: %v", key, points[0].Attributes)
		}
	}
}

// A request whose handler panicked is recorded with the 500 the recovery answered, since the middleware runs outside it.
func TestHTTPMetricsRecordPanics(t *testing.T) {
	points := collectHTTPDurations(t, func(r *gin.Engine) { r.GET("/boom", func(*gin.Context) { panic("boom") }) }, httptest.NewRequest(http.MethodGet, "/boom", nil))
	if len(points) != 1 {
		t.Fatalf("data points = %+v, want the panicked request", points)
	}
	if status, _ := points[0].Attributes.Value("http.response.status_code"); status.AsInt64() != http.StatusInternalServerError {
		t.Errorf("status = %v, want 500", points[0].Attributes)
	}
}
