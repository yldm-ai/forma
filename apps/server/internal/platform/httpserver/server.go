// Package httpserver owns the gin engine, the middleware every request passes through, and graceful shutdown.
package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"

	"github.com/yldm-tech/forma/apps/server/internal/platform/config"
)

const requestIDHeader = "X-Request-Id"

type Server struct {
	srv             *http.Server
	shutdownTimeout time.Duration
	log             *slog.Logger
}

// NewEngine builds the engine with the middleware stack; outer runs right after the request id, outside everything else. cfg decides the Content-Security-Policy (see contentSecurityPolicy). Feature handlers are mounted by the caller.
func NewEngine(cfg config.Config, log *slog.Logger, outer ...gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	// gin's own ClientIP is never consulted: httpapi.ClientIPResolver derives the address from TRUSTED_PROXY_HOP_COUNT (and CLIENT_IP_HEADER with TRUSTED_PROXY_CIDRS), and trusting no proxy here keeps the two from disagreeing.
	if err := r.SetTrustedProxies(nil); err != nil {
		panic(fmt.Sprintf("disable trusted proxies: %v", err))
	}
	r.HandleMethodNotAllowed = true
	r.Use(requestID())
	// outer middleware (the telemetry) wraps the panic recovery, so it sees a request that panicked with the 500 the recovery answered.
	r.Use(outer...)
	r.Use(securityHeaders(cfg), accessLog(log), recovery(log), reportServerErrors())
	r.Use(noTransformHTML(), compressionPolicy())
	return r
}

// New serves engine with its responses compressed (see Compress).
func New(cfg config.Config, engine *gin.Engine, log *slog.Logger) *Server {
	return &Server{
		srv: &http.Server{
			Addr:              cfg.HTTPAddr,
			Handler:           Compress(engine),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		},
		shutdownTimeout: cfg.ShutdownTimeout,
		log:             log,
	}
}

// Run serves until ctx is cancelled, then drains in-flight requests for up to the shutdown timeout.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		s.log.Info("http server listening", "addr", s.srv.Addr)
		if err := s.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	s.log.Info("http server shutting down", "timeout", s.shutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	if err := s.srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("http server shutdown: %w", err)
	}
	return <-errCh
}

// RequestID returns the id the requestID middleware assigned to this request.
func RequestID(c *gin.Context) string {
	return c.GetString(requestIDHeader)
}

// SetRequestID makes id the request id of a request served in-process on behalf of another one, as MCP runs the v3 operations its tools call, so problems and logs carry the outer request's id.
func SetRequestID(c *gin.Context, id string) {
	c.Set(requestIDHeader, id)
}

// requestID keeps an inbound X-Request-Id (a gateway may already have set one) or mints one, and echoes it back.
func requestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader(requestIDHeader)
		if id == "" || len(id) > 128 {
			var b [16]byte
			_, _ = rand.Read(b[:])
			id = hex.EncodeToString(b[:])
		}
		c.Set(requestIDHeader, id)
		c.Header(requestIDHeader, id)
		c.Next()
	}
}

// loopbackHosts are forma2's LOOPBACK_HOSTS (apps/web/lib/optimizable-image-hosts.mjs).
var loopbackHosts = []string{"localhost", "127.0.0.1"}

// contentSecurityPolicy is forma2's policy (apps/web/next.config.mjs headers()), without the frame-ancestors directive, which depends on the path. forma2 added the loopback origins to img-src and connect-src outside production and under E2E_TESTING, so a browser could load from and upload to a local http S3 service such as RustFS; production allows only https and wss beside its own origin. forma2's development policy also added 'unsafe-eval' to script-src for Next.js's development bundles; the Go server never serves a development bundle (in development the SPA comes from the Vite dev server, under its own headers), so that source is not carried over. Every response gets it; the HTML documents the server renders replace it with DocumentPolicy.
func contentSecurityPolicy(cfg config.Config) string {
	return policyWith(cfg, "'self' 'unsafe-inline' https:", "'self' data: https:")
}

// DocumentPolicy is the Content-Security-Policy, without frame-ancestors, of an HTML document whose scripts the server knows: the admin SPA's and the public survey pages'. Its script-src is 'self' and scriptSources only, with neither 'unsafe-inline' nor a blanket https:, so markup that reaches the page cannot run an inline script, an event handler attribute or a javascript: URL, nor load a script from a host the page does not name; object-src is 'none', since no page embeds a plugin; worker-src adds blob: to 'self', for the workers a running script builds from its own code (Sentry's session replay compresses in one). The other directives are contentSecurityPolicy's: images, media, fonts and styles still come from any https host, connections reach the presigned storage URLs uploads go to, and frames show the videos and Cal.com bookings a survey embeds from their own hosts. A response sends it with SetDocumentPolicy.
func DocumentPolicy(cfg config.Config, scriptSources ...string) string {
	return policyWith(cfg, strings.Join(append([]string{"'self'"}, scriptSources...), " "), "'none'") + "; worker-src 'self' blob:"
}

// policyWith is forma2's policy with the given script-src and object-src sources.
func policyWith(cfg config.Config, scriptSrc, objectSrc string) string {
	loopback := ""
	if sources := loopbackSources(cfg); len(sources) > 0 {
		loopback = " " + strings.Join(sources, " ")
	}
	return "default-src 'self'; script-src " + scriptSrc + "; style-src 'self' 'unsafe-inline' https:; img-src 'self' blob: data:" + loopback + " https:; font-src 'self' data: https:; connect-src 'self'" + loopback + " https: wss:; frame-src 'self' https://app.cal.com https:; media-src 'self' https:; object-src " + objectSrc + "; base-uri 'self'; form-action 'self'"
}

// loopbackSources is forma2's devLoopbackSources: outside production (NODE_ENV set to anything but production; unset is production, as it was for forma2's production build) or under E2E_TESTING, any port of an http loopback host, then each of WEBAPP_URL, AUTH_URL and S3_ENDPOINT_URL that is on a loopback host, under both loopback spellings, each source once.
func loopbackSources(cfg config.Config) []string {
	production := cfg.Telemetry.NodeEnv == "" || cfg.Telemetry.NodeEnv == "production"
	if production && !cfg.E2ETesting {
		return nil
	}
	sources := make([]string, 0, len(loopbackHosts)+6)
	for _, host := range loopbackHosts {
		sources = append(sources, "http://"+host+":*")
	}
	for _, u := range []*url.URL{cfg.WebAppURL, cfg.SSO.AuthURL, cfg.S3.EndpointURL} {
		for _, origin := range loopbackOriginVariants(u) {
			if !slices.Contains(sources, origin) {
				sources = append(sources, origin)
			}
		}
	}
	return sources
}

// loopbackOriginVariants is forma2's getLoopbackOriginVariants: an http(s) URL on a loopback host as an origin under its own host and under the other loopback spelling, with the port as a WHATWG URL reports it (none for the scheme's default port); nothing for any other URL.
func loopbackOriginVariants(u *url.URL) []string {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	if !slices.Contains(loopbackHosts, host) {
		return nil
	}
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		port = ":" + port
	}
	alternate := "localhost"
	if host == "localhost" {
		alternate = "127.0.0.1"
	}
	return []string{u.Scheme + "://" + host + port, u.Scheme + "://" + alternate + port}
}

// frameAncestorsKey holds, on the request context, the frame-ancestors directive securityHeaders chose for the path, which SetDocumentPolicy appends.
const frameAncestorsKey = "httpserver.frameAncestors"

// securityHeaders sets the headers forma2 sent on every response. Only the public survey pages (/s/..., /c/...) may be framed by any site, since customers embed them; everything else, the admin SPA first, may be framed only by itself, so another site cannot overlay it to steer a click (clickjacking). The referrer policy keeps a token-bearing URL such as /invite?token= from leaving the origin in a Referer header.
func securityHeaders(cfg config.Config) gin.HandlerFunc {
	policy := contentSecurityPolicy(cfg)
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		frameAncestors := "; frame-ancestors 'self'"
		if p := c.Request.URL.Path; strings.HasPrefix(p, "/s/") || strings.HasPrefix(p, "/c/") {
			frameAncestors = "; frame-ancestors *"
		} else {
			h.Set("X-Frame-Options", "SAMEORIGIN")
		}
		h.Set("Content-Security-Policy", policy+frameAncestors)
		c.Set(frameAncestorsKey, frameAncestors)
		c.Next()
	}
}

// SetDocumentPolicy answers the response with policy (a DocumentPolicy) and the path's frame-ancestors directive in place of the policy every response gets. Only the HTML documents whose every script the server knows call it; the frozen APIs and the SDK bundles keep forma2's policy byte for byte. A request that did not pass securityHeaders keeps whatever it has.
func SetDocumentPolicy(c *gin.Context, policy string) {
	if frameAncestors, ok := c.Get(frameAncestorsKey); ok {
		c.Header("Content-Security-Policy", policy+frameAncestors.(string))
	}
}

func accessLog(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		// Probes run every few seconds per pod; logging them buries everything else.
		if c.Request.URL.Path == "/health" || c.Request.URL.Path == "/health/ready" {
			return
		}
		level := slog.LevelInfo
		if c.Writer.Status() >= http.StatusInternalServerError {
			level = slog.LevelError
		}
		log.LogAttrs(c.Request.Context(), level, "http request",
			slog.String("request_id", c.GetString(requestIDHeader)),
			slog.String("method", c.Request.Method),
			slog.String("route", routeOf(c)),
			slog.Int("status", c.Writer.Status()),
			slog.Duration("duration", time.Since(start)),
		)
	}
}

func recovery(log *slog.Logger) gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, recovered any) {
		log.ErrorContext(c.Request.Context(), "panic serving request",
			"request_id", c.GetString(requestIDHeader),
			"route", routeOf(c),
			"panic", recovered,
		)
		// Reported from inside the recovering goroutine, so the event's stack trace is the panic's.
		err, ok := recovered.(error)
		if !ok {
			err = fmt.Errorf("%v", recovered)
		}
		withErrorScope(c, http.StatusInternalServerError, func(hub *sentry.Hub) { hub.CaptureException(err) })
		// Same envelope and wording as an unexpected error returned by a handler (see httpapi.ErrorHandler).
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"code": "internal_server_error", "message": "Something went wrong while executing the operation."})
	})
}

// routeOf returns the matched route pattern. Unmatched requests (the SPA fallback, 404s) are logged by a fixed label rather than their raw path, which can carry tokens such as a personal survey link.
func routeOf(c *gin.Context) string {
	if r := c.FullPath(); r != "" {
		return r
	}
	return "(unmatched)"
}

// apiVersionPattern reads the API version off a path, forma2's getApiVersionFromPath.
var apiVersionPattern = regexp.MustCompile(`^/api/(v[123])(?:/|$)`)

// reportServerErrors is forma2's API error reporter: a request answered with a 500 is reported to Sentry, when Sentry is set up, with the error a handler recorded or, without one, forma2's synthetic "API <version> error, id: <request id>". Panics are reported by recovery instead, with their stack. The other 5xx are answers a handler chose: a failed readiness probe, a feature that is not configured, a provider that refused. A request its client gave up on fails for that reason alone, so it is not reported either.
func reportServerErrors() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		status := c.Writer.Status()
		if status != http.StatusInternalServerError || errors.Is(c.Request.Context().Err(), context.Canceled) {
			return
		}
		withErrorScope(c, status, func(hub *sentry.Hub) {
			// Every one of these is captured from this line, so by their stacks they would all be one issue; the route tells them apart. A panic's stack holds where it happened.
			hub.Scope().SetFingerprint([]string{"{{ default }}", c.Request.Method, routeOf(c)})
			err := c.Errors.Last()
			if err != nil {
				hub.CaptureException(err.Err)
				return
			}
			version := apiVersion(c.Request.URL.Path)
			if version == "unknown" {
				hub.CaptureException(fmt.Errorf("API error, id: %s", RequestID(c)))
				return
			}
			hub.CaptureException(fmt.Errorf("API %s error, id: %s", strings.ToUpper(version), RequestID(c)))
		})
	}
}

// withErrorScope reports to Sentry, when it is set up, in a scope tagged as forma2 tagged API errors, plus the status. The path is the route pattern, never the raw path, which can carry a token. The error may quote anything: the client's BeforeSend (telemetry.scrubSentryEvent) reduces it to its types before it is sent.
func withErrorScope(c *gin.Context, status int, report func(hub *sentry.Hub)) {
	hub := sentry.CurrentHub()
	if hub.Client() == nil {
		return
	}
	hub = hub.Clone()
	version := apiVersion(c.Request.URL.Path)
	hub.WithScope(func(scope *sentry.Scope) {
		scope.SetLevel(sentry.LevelError)
		scope.SetTags(map[string]string{"apiVersion": version, "correlationId": RequestID(c), "method": c.Request.Method, "path": routeOf(c), "status": strconv.Itoa(status)})
		report(hub)
	})
}

func apiVersion(path string) string {
	if m := apiVersionPattern.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return "unknown"
}
