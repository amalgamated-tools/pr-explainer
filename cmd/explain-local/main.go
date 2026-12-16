// Command explain-local runs the pipeline directly on one PR, with no
// webhook or workflow. Use it to iterate on prompts and output quality.
//
//	go run ./cmd/explain-local owner/repo#123          # print markdown
//	go run ./cmd/explain-local --post owner/repo#123   # also post the comment
//	go run ./cmd/explain-local --writer claude-sonnet-5.5 owner/repo#123   # override a model
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/amalgamated-tools/pr-explainer/internal/pipeline"
)

func main() {
	post := flag.Bool("post", false, "post or update the PR comment")
	out := flag.String("out", "", "also write the markdown to this file")
	writer := flag.String("writer", "", "writer model (default: WRITER_MODEL or Opus 5.5)")
	critic := flag.String("critic", "", "critic model (default: CRITIC_MODEL or Sonnet 5.5)")
	bots := flag.Bool("include-bots", false, "explain PRs opened by bots too")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: explain-local [--post] [--out file.md] owner/repo#123")
		os.Exit(2)
	}
	repo, numStr, ok := strings.Cut(flag.Arg(0), "#")
	num, err := strconv.Atoi(numStr)
	if !ok || err != nil {
		log.Fatalf("bad PR reference %q", flag.Arg(0))
	}

	cfg, err := pipeline.ConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	cfg.Post = *post
	cfg.Debounce = 0
	cfg.IncludeBots = *bots
	if *writer != "" {
		cfg.WriterModel = *writer
	}
	if *critic != "" {
		cfg.CriticModel = *critic
	}
	cfg.Logf = func(format string, args ...any) { log.Printf(format, args...) }

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	owner, name, _ := strings.Cut(repo, "/")
	inst, err := cfg.App.FindInstallation(ctx, owner, name)
	if err != nil {
		log.Fatal(err)
	}
	t0 := time.Now()
	res, err := pipeline.Run(ctx, cfg, pipeline.Request{Repo: repo, Number: num, InstallationID: inst})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%s in %s, cost ≈ $%.2f %s", res.Status, time.Since(t0).Round(time.Second), res.CostUSD, res.Reason)
	if res.Markdown != "" {
		fmt.Println(res.Markdown)
		if *out != "" {
			if err := os.WriteFile(*out, []byte(res.Markdown), 0o644); err != nil {
				log.Fatal(err)
			}
		}
	}
}
