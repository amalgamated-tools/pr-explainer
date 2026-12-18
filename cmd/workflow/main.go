// Command workflow is the Render Workflow service. It registers one task,
// explainPR, which the webhook service starts on every PR push.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/render-oss/sdk/go/pkg/tasks"

	"github.com/amalgamated-tools/pr-explainer/internal/agent"
	"github.com/amalgamated-tools/pr-explainer/internal/pipeline"
	"github.com/amalgamated-tools/pr-explainer/internal/telemetry"
)

var otelp = &telemetry.Providers{}

// explainPR explains one PR head. Arguments are positional JSON values:
// ["owner/repo", 42, "<head sha>", <installation id>].
func explainPR(tctx tasks.TaskContext, repo string, number int, sha string, installationID int) (_ string, err error) {
	t0 := time.Now()
	md := tctx.Metadata()
	logger := slog.With("task_run_id", md.TaskRunID, "repo", repo, "pr", number, "sha", sha)
	var res pipeline.Result
	defer func() {
		// Record and export before returning: the instance may be stopped
		// right after the task ends.
		status := res.Status
		if err != nil {
			status = "failed"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		telemetry.Run(ctx, repo, status, time.Since(t0))
		if u := res.Usage; u != nil {
			telemetry.Usage(ctx, repo, u.CostUSD(), u.ToolCalls, tokenCounts(u))
		}
		if ferr := otelp.Flush(ctx); ferr != nil {
			fmt.Fprintf(os.Stderr, "otel flush: %v\n", ferr)
		}
	}()

	cfg, err := pipeline.ConfigFromEnv()
	if err != nil {
		logger.Error("bad config", "err", err)
		return "", err
	}
	cfg.Logf = func(format string, args ...any) { logger.Info(fmt.Sprintf(format, args...)) }
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	req := pipeline.Request{Repo: repo, Number: number, SHA: sha, InstallationID: int64(installationID)}
	res, err = pipeline.Run(ctx, cfg, req)
	if err != nil {
		logger.Error("failed", "err", err)
		pipeline.ReportFailure(context.Background(), cfg, req, err)
		return "", err
	}
	logger.Info("done", "status", res.Status, "reason", res.Reason, "cost_usd", res.CostUSD, "duration_s", time.Since(t0).Seconds())
	out, _ := json.Marshal(res)
	return string(out), nil
}

// tokenCounts flattens usage to input, output, cache read, cache write.
func tokenCounts(u *agent.Usage) map[string][4]int64 {
	out := map[string][4]int64{}
	for model, m := range u.ByModel {
		out[model] = [4]int64{m.Input, m.Output, m.CacheRead, m.CacheWrite}
	}
	return out
}

func main() {
	p, err := telemetry.Setup(context.Background(), "pr-explainer-workflow")
	if err != nil {
		log.Printf("telemetry: %v", err) // keep running; logs still reach stderr
	}
	otelp = p
	// No automatic retries: a retry would re-wait the debounce and re-spend
	// tokens; the next push or a manual re-run covers transient failures.
	tasks.MustRegister(explainPR)
	tasks.Start()
}
