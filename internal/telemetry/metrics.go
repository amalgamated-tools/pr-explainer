package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Instruments come from the global meter, which forwards to the provider
// Setup installs (or does nothing if there is none). Repo is the only
// per-PR attribute: PR numbers and SHAs belong in logs, not metric labels.
var (
	meter = otel.Meter(Scope)

	runs = must(meter.Int64Counter("prexplainer.runs",
		metric.WithDescription("Finished task runs, by status (posted, printed, reused, superseded, skipped, failed)."),
		metric.WithUnit("{run}")))
	runDuration = must(meter.Float64Histogram("prexplainer.run.duration",
		metric.WithDescription("Wall time of a task run, including the wait for more pushes."),
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(5, 15, 30, 60, 90, 120, 180, 240, 300, 420, 600, 900, 1500)))
	stepDuration = must(meter.Float64Histogram("prexplainer.step.duration",
		metric.WithDescription("Wall time of one pipeline step."),
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.5, 1, 2, 5, 10, 20, 30, 45, 60, 90, 120, 180, 300)))
	cost = must(meter.Float64Counter("prexplainer.cost",
		metric.WithDescription("Estimated model spend from token counts."),
		metric.WithUnit("USD")))
	tokens = must(meter.Int64Counter("prexplainer.tokens",
		metric.WithDescription("Model tokens, by model and type (input, output, cache_read, cache_write)."),
		metric.WithUnit("{token}")))
	toolCalls = must(meter.Int64Counter("prexplainer.tool_calls",
		metric.WithDescription("Tool calls the writer made in the sandbox."),
		metric.WithUnit("{call}")))
	claims = must(meter.Int64Counter("prexplainer.claims",
		metric.WithDescription("Claims by outcome: checked, flagged, corrected, removed."),
		metric.WithUnit("{claim}")))
	webhooks = must(meter.Int64Counter("prexplainer.webhook.events",
		metric.WithDescription("Pull request webhook events, by action and outcome."),
		metric.WithUnit("{event}")))
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func repoAttr(repo string) attribute.KeyValue { return attribute.String("repo", repo) }

// Step starts timing a pipeline step and returns the function that records
// it. Only the first call records, so callers can both call it when the step
// succeeds and defer it to cover error and early-stop returns.
func Step(ctx context.Context, repo, step string) func() {
	t0 := time.Now()
	var once sync.Once
	return func() {
		once.Do(func() {
			// A cancelled run still gets its sample recorded.
			stepDuration.Record(context.WithoutCancel(ctx), time.Since(t0).Seconds(),
				metric.WithAttributes(repoAttr(repo), attribute.String("step", step)))
		})
	}
}

// Run records one finished task run.
func Run(ctx context.Context, repo, status string, d time.Duration) {
	attrs := metric.WithAttributes(repoAttr(repo), attribute.String("status", status))
	runs.Add(ctx, 1, attrs)
	runDuration.Record(ctx, d.Seconds(), attrs)
}

// Usage records a run's model spend and tool calls.
func Usage(ctx context.Context, repo string, usd float64, nTools int, byModel map[string][4]int64) {
	r := repoAttr(repo)
	if usd > 0 {
		cost.Add(ctx, usd, metric.WithAttributes(r))
	}
	if nTools > 0 {
		toolCalls.Add(ctx, int64(nTools), metric.WithAttributes(r))
	}
	for model, n := range byModel {
		for i, typ := range [4]string{"input", "output", "cache_read", "cache_write"} {
			if n[i] > 0 {
				tokens.Add(ctx, n[i], metric.WithAttributes(r,
					attribute.String("model", model), attribute.String("type", typ)))
			}
		}
	}
}

// Claims records claim counts by outcome; zero counts are skipped.
func Claims(ctx context.Context, repo string, checked, flagged, corrected, removed int) {
	for outcome, n := range map[string]int{"checked": checked, "flagged": flagged, "corrected": corrected, "removed": removed} {
		if n > 0 {
			claims.Add(ctx, int64(n), metric.WithAttributes(repoAttr(repo), attribute.String("outcome", outcome)))
		}
	}
}

// Webhook records one pull request event the webhook handled.
func Webhook(ctx context.Context, repo, action, outcome string) {
	webhooks.Add(ctx, 1, metric.WithAttributes(repoAttr(repo),
		attribute.String("action", action), attribute.String("outcome", outcome)))
}
