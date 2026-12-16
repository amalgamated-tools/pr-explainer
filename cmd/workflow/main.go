// Command workflow is the Render Workflow service. It registers one task,
// explainPR, which the webhook service starts on every PR push.
package main

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/render-oss/sdk/go/pkg/tasks"

	"github.com/amalgamated-tools/pr-explainer/internal/pipeline"
)

// explainPR explains one PR head. Arguments are positional JSON values:
// ["owner/repo", 42, "<head sha>", <installation id>].
func explainPR(tctx tasks.TaskContext, repo string, number int, sha string, installationID int) (string, error) {
	cfg, err := pipeline.ConfigFromEnv()
	if err != nil {
		return "", err
	}
	md := tctx.Metadata()
	cfg.Logf = func(format string, args ...any) {
		log.Printf("[%s %s#%d] "+format, append([]any{md.TaskRunID, repo, number}, args...)...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	req := pipeline.Request{Repo: repo, Number: number, SHA: sha, InstallationID: int64(installationID)}
	res, err := pipeline.Run(ctx, cfg, req)
	if err != nil {
		cfg.Logf("failed: %v", err)
		pipeline.ReportFailure(context.Background(), cfg, req, err)
		return "", err
	}
	cfg.Logf("%s %s (cost ≈ $%.2f)", res.Status, res.Reason, res.CostUSD)
	out, _ := json.Marshal(res)
	return string(out), nil
}

func main() {
	// No automatic retries: a retry would re-wait the debounce and re-spend
	// tokens; the next push or a manual re-run covers transient failures.
	tasks.MustRegister(explainPR)
	tasks.Start()
}
