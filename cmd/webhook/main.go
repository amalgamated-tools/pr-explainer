// Command webhook receives GitHub App webhooks and starts an explainPR task
// run per PR push. It answers GitHub within milliseconds; all slow work
// happens in the workflow.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/go-github/v88/github"
	"github.com/render-oss/sdk/go/pkg/render"

	"github.com/amalgamated-tools/pr-explainer/internal/gh"
	rnd "github.com/amalgamated-tools/pr-explainer/internal/render"
	"github.com/amalgamated-tools/pr-explainer/internal/telemetry"
)

type server struct {
	secret []byte
	app    gh.AppConfig
	rc     *render.Client
	slug   render.TaskSlug
}

func main() {
	p, err := telemetry.Setup(context.Background(), "pr-explainer-webhook")
	if err != nil {
		log.Printf("telemetry: %v", err) // keep running; logs still reach stderr
	}
	defer p.Shutdown(context.Background())
	app, err := gh.AppConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	secret := os.Getenv("GITHUB_WEBHOOK_SECRET")
	if secret == "" {
		log.Fatal("GITHUB_WEBHOOK_SECRET is not set")
	}
	rc, err := render.NewClient()
	if err != nil {
		log.Fatal(err)
	}
	s := &server{
		secret: []byte(secret),
		app:    app,
		rc:     rc,
		slug:   render.TaskSlug(envOr("WORKFLOW_SLUG", "pr-explainer") + "/explainPR"),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /webhook", s.webhook)
	addr := ":" + envOr("PORT", "10000")
	log.Printf("listening on %s, starting %s", addr, s.slug)
	srv := &http.Server{Addr: addr, Handler: mux}
	drained := make(chan struct{})
	go func() {
		// Render sends SIGTERM before stopping an instance. Let in-flight
		// webhooks finish, then the deferred Shutdown flushes telemetry.
		defer close(drained)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	// ListenAndServe returns as soon as the listener closes; wait for the
	// handlers still running.
	<-drained
}

func (s *server) webhook(w http.ResponseWriter, r *http.Request) {
	payload, err := github.ValidatePayload(r, s.secret)
	if err != nil {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	event, err := github.ParseWebHook(github.WebHookType(r), payload)
	if err != nil {
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}
	pe, ok := event.(*github.PullRequestEvent)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	repo := pe.GetRepo().GetFullName()
	num := pe.GetNumber()
	sha := pe.GetPullRequest().GetHead().GetSHA()
	inst := pe.GetInstallation().GetID()
	switch pe.GetAction() {
	case "opened", "synchronize", "reopened", "ready_for_review":
	case "closed":
		// A run in progress stops at its next step check; clear the
		// "updating" banner now, since no update is coming.
		log.Printf("%s#%d: closed (merged=%v)", repo, num, pe.GetPullRequest().GetMerged())
		telemetry.Webhook(r.Context(), repo, pe.GetAction(), "closed")
		w.WriteHeader(http.StatusNoContent)
		go s.clearStatus(repo, num, inst)
		return
	default:
		telemetry.Webhook(r.Context(), repo, pe.GetAction(), "ignored")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Bot PRs (dependabot etc.) are skipped here, before a task starts.
	if pe.GetPullRequest().GetUser().GetType() == "Bot" {
		log.Printf("%s#%d@%.7s: %s by bot %s, skipped", repo, num, sha, pe.GetAction(), pe.GetPullRequest().GetUser().GetLogin())
		telemetry.Webhook(r.Context(), repo, pe.GetAction(), "bot")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Start the run with an idempotency key, so GitHub redelivering the same
	// event doesn't start a second run.
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var input render.TaskData
	_ = input.FromTaskData0([]any{repo, num, sha, inst})
	run, err := s.rc.Workflows.RunTask(ctx, s.slug, input, render.WithIdempotencyKey(fmt.Sprintf("%s#%d@%s", repo, num, sha)))
	if err != nil {
		log.Printf("%s#%d@%.7s: start task: %v", repo, num, sha, err)
		telemetry.Webhook(r.Context(), repo, pe.GetAction(), "start_failed")
		http.Error(w, "could not start run", http.StatusBadGateway) // GitHub shows it as a failed delivery
		return
	}
	log.Printf("%s#%d@%.7s: %s → task run %s", repo, num, sha, pe.GetAction(), run.Id)
	telemetry.Webhook(r.Context(), repo, pe.GetAction(), "started")
	w.WriteHeader(http.StatusAccepted)

	// Mark the existing explanation as outdated right away. No LLM involved.
	if pe.GetAction() == "synchronize" {
		go s.markUpdating(repo, num, sha, inst)
	}
}

func (s *server) markUpdating(repoName string, num int, sha string, inst int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo, err := s.app.Repo(inst, repoName)
	if err != nil {
		return
	}
	c, err := repo.FindComment(ctx, num)
	if err != nil || c == nil || c.SHA == sha {
		return
	}
	if err := repo.UpsertComment(ctx, num, c, gh.WithStatus(c.Body, rnd.Updating(sha, c.SHA))); err != nil {
		log.Printf("%s#%d: mark updating: %v", repoName, num, err)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func (s *server) clearStatus(repoName string, num int, inst int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo, err := s.app.Repo(inst, repoName)
	if err != nil {
		return
	}
	c, err := repo.FindComment(ctx, num)
	if err != nil || c == nil {
		return
	}
	if body := gh.WithStatus(c.Body, ""); body != c.Body {
		if err := repo.UpsertComment(ctx, num, c, body); err != nil {
			log.Printf("%s#%d: clear status: %v", repoName, num, err)
		}
	}
}
