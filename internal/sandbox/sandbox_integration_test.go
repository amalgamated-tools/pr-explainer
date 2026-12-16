//go:build integration

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/render-oss/sdk/go/pkg/render"
)

// go test -tags integration ./internal/sandbox/ -run TestSmoke -v
// Needs RENDER_API_KEY and RENDER_WORKSPACE_ID. Creates and terminates one sandbox.
func TestSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c, err := render.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(ctx, c, "pr-explainer-smoke")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sandbox %s running", b.ID)
	defer func() {
		if err := b.Close(); err != nil {
			t.Errorf("terminate %s: %v", b.ID, err)
		}
	}()

	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "pkg"), 0o755)
	os.WriteFile(filepath.Join(dir, "pkg", "a.go"), []byte("package pkg\n\nfunc Hello() string { return \"hi\" }\n"), 0o644)
	if err := b.Upload(ctx, dir, Head); err != nil {
		t.Fatalf("upload: %v", err)
	}

	out, code, err := b.Run(ctx, "cd "+Head+" && awk '{printf \"%6d | %s\\n\", NR, $0}' pkg/a.go && grep -rn Hello .", 30*time.Second, 10000)
	if err != nil || code != 0 {
		t.Fatalf("run: code=%d err=%v out=%s", code, err, out)
	}
	t.Logf("output:\n%s", out)
	if !strings.Contains(out, "     3 | func Hello()") || !strings.Contains(out, "./pkg/a.go:3:") {
		t.Errorf("unexpected output")
	}

	tools, _, _ := b.Run(ctx, "for t in rg grep awk sed find timeout git; do command -v $t >/dev/null && echo \"have $t\" || echo \"missing $t\"; done", 10*time.Second, 2000)
	t.Logf("tools:\n%s", tools)

	net, code, _ := b.Run(ctx, "(command -v curl >/dev/null && curl -sS -m 5 https://github.com -o /dev/null) || (exec 3<>/dev/tcp/140.82.112.3/443) ", 15*time.Second, 2000)
	t.Logf("egress attempt exit=%d: %s", code, net)
	if code == 0 {
		t.Errorf("deny-all sandbox reached the network")
	}
}
