// Package telemetry sets up logging and OpenTelemetry for the commands.
//
// Logs always go to stderr through slog; the standard library's log package
// is routed there too. OTLP export is opt-in through the standard
// environment variables:
//
//   - metrics: OTEL_EXPORTER_OTLP_METRICS_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT
//   - logs:    OTEL_EXPORTER_OTLP_LOGS_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT
//
// OTEL_SDK_DISABLED=true, or OTEL_METRICS_EXPORTER / OTEL_LOGS_EXPORTER set
// to "none", turns a signal off. Headers, timeouts, protocol details and
// OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES are read by the SDK as usual.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/log/global"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Scope is the instrumentation scope for this app's logs and metrics.
const Scope = "github.com/amalgamated-tools/pr-explainer"

// Providers holds what Setup started. The zero value is valid and does
// nothing, so callers can always defer Shutdown and call Flush.
type Providers struct {
	meter  *sdkmetric.MeterProvider
	logger *sdklog.LoggerProvider
}

// Setup installs the default slog logger and, when configured, the global
// OTLP meter and logger providers. service is the default service.name;
// OTEL_SERVICE_NAME overrides it. Exporter errors are reported, not fatal:
// the app keeps running and logs to stderr.
func Setup(ctx context.Context, service string) (*Providers, error) {
	p := &Providers{}
	stderr := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{ReplaceAttr: dropTime})
	var errs []error

	metricsOn, logsOn := enabled("METRICS"), enabled("LOGS")
	var res *resource.Resource
	if metricsOn || logsOn {
		var err error
		res, err = newResource(ctx, service)
		if err != nil {
			errs = append(errs, fmt.Errorf("otel resource: %w", err))
		}
	}
	if metricsOn {
		exp, err := otlpmetrichttp.New(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("otlp metrics exporter: %w", err))
		} else {
			p.meter = sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
				sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)))
			otel.SetMeterProvider(p.meter)
		}
	}
	handler := slog.Handler(stderr)
	if logsOn {
		exp, err := otlploghttp.New(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("otlp logs exporter: %w", err))
		} else {
			p.logger = sdklog.NewLoggerProvider(sdklog.WithResource(res),
				sdklog.WithProcessor(sdklog.NewBatchProcessor(exp)))
			global.SetLoggerProvider(p.logger)
			handler = slog.NewMultiHandler(stderr, otelslog.NewHandler(Scope, otelslog.WithLoggerProvider(p.logger)))
		}
	}
	// SetDefault also routes the log package through handler.
	slog.SetDefault(slog.New(handler))
	log.SetFlags(0)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		// Straight to stderr: going through slog could loop back into
		// the failing exporter.
		fmt.Fprintf(os.Stderr, "otel: %v\n", err)
	}))
	return p, errors.Join(errs...)
}

// Flush exports everything recorded so far. Workflow tasks call it at the end
// of each run, because the process can be stopped without a clean exit.
func (p *Providers) Flush(ctx context.Context) error {
	return p.both(ctx, (*sdkmetric.MeterProvider).ForceFlush, (*sdklog.LoggerProvider).ForceFlush)
}

// Shutdown flushes and stops the providers.
func (p *Providers) Shutdown(ctx context.Context) error {
	return p.both(ctx, (*sdkmetric.MeterProvider).Shutdown, (*sdklog.LoggerProvider).Shutdown)
}

// both runs the metric and log operations at the same time, so a slow or
// unreachable endpoint for one signal can't use up the other's deadline.
func (p *Providers) both(ctx context.Context,
	m func(*sdkmetric.MeterProvider, context.Context) error,
	l func(*sdklog.LoggerProvider, context.Context) error) error {
	var wg sync.WaitGroup
	var merr, lerr error
	if p.meter != nil {
		wg.Go(func() { merr = m(p.meter, ctx) })
	}
	if p.logger != nil {
		wg.Go(func() { lerr = l(p.logger, ctx) })
	}
	wg.Wait()
	return errors.Join(merr, lerr)
}

// enabled reports whether OTLP export is configured for a signal
// ("METRICS" or "LOGS").
func enabled(signal string) bool {
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") ||
		strings.EqualFold(os.Getenv("OTEL_"+signal+"_EXPORTER"), "none") {
		return false
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_"+signal+"_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""
}

func newResource(ctx context.Context, service string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{attribute.String("service.name", service)}
	// Set by Render on its services; harmless when absent.
	for env, key := range map[string]string{
		"RENDER_GIT_COMMIT":   "service.version",
		"RENDER_SERVICE_NAME": "render.service.name",
		"RENDER_INSTANCE_ID":  "service.instance.id",
	} {
		if v := os.Getenv(env); v != "" {
			attrs = append(attrs, attribute.String(key, v))
		}
	}
	// Later options win, so OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES
	// override the defaults above.
	return resource.New(ctx, resource.WithTelemetrySDK(), resource.WithAttributes(attrs...),
		resource.WithFromEnv())
}

// dropTime removes slog's timestamp: Render's log viewer adds its own.
func dropTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey {
		return slog.Attr{}
	}
	return a
}
