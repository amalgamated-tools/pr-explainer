// Package sandbox runs read-only code inspection inside a Render Sandbox.
//
// The sandbox holds only the repository trees (head and base) and has no
// network. Tokens and API keys never enter it, so anything the repository
// contains — including prompt injection — cannot reach the outside world.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/render-oss/sdk/go/pkg/render"
)

const (
	Root = "/work"
	Head = Root + "/head"
	Base = Root + "/base"
)

type Box struct {
	c  *render.Client
	ID string
}

// New creates a deny-all sandbox and waits until it is running. The caller
// must defer Close.
func New(ctx context.Context, c *render.Client, name string) (*Box, error) {
	sb, err := c.Sandboxes.Create(ctx, render.CreateSandboxParams{
		Name:           name,
		TimeoutSeconds: 1800,
		NetworkPolicy:  &render.NetworkPolicy{Type: "deny-all"},
	})
	if err != nil {
		return nil, fmt.Errorf("create sandbox: %w", err)
	}
	b := &Box{c: c, ID: sb.ID}
	deadline := time.Now().Add(2 * time.Minute)
	for sb.Status != "running" {
		switch sb.Status {
		case "errored", "terminated":
			b.Close()
			return nil, fmt.Errorf("sandbox %s is %s", sb.ID, sb.Status)
		}
		if time.Now().After(deadline) {
			b.Close()
			return nil, fmt.Errorf("sandbox %s not running after 2m (status %s)", sb.ID, sb.Status)
		}
		select {
		case <-ctx.Done():
			b.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		if sb, err = c.Sandboxes.FromID(ctx, b.ID); err != nil {
			b.Close()
			return nil, fmt.Errorf("poll sandbox: %w", err)
		}
	}
	return b, nil
}

// Upload copies a local directory into the sandbox at remote.
func (b *Box) Upload(ctx context.Context, localDir, remote string) error {
	return b.c.Sandboxes.CopyTo(ctx, b.ID, localDir, remote)
}

// Run executes a bash command with a guest-side timeout and returns combined
// stdout (stderr appended), capped at maxBytes, and the exit code.
func (b *Box) Run(ctx context.Context, cmd string, timeout time.Duration, maxBytes int) (string, int, error) {
	full := fmt.Sprintf("timeout -k 2 %d bash -c %s", int(timeout.Seconds()), Quote(cmd))
	var out, errOut strings.Builder
	exit := -1
	truncated := false
	for ev, err := range b.c.Sandboxes.Exec(ctx, b.ID, full) {
		if err != nil {
			return out.String(), exit, fmt.Errorf("exec: %w", err)
		}
		switch e := ev.(type) {
		case render.SandboxExecOutput:
			dst := &out
			if e.Stream == "stderr" {
				dst = &errOut
			}
			if out.Len()+errOut.Len() < maxBytes {
				dst.WriteString(e.Data)
			} else {
				truncated = true
			}
		case render.SandboxExecExit:
			exit = e.ExitCode
		}
	}
	if exit == -1 {
		return out.String(), exit, errors.New("exec stream ended without an exit code")
	}
	s := out.String()
	if errOut.Len() > 0 {
		s += "\n[stderr]\n" + errOut.String()
	}
	if len(s) > maxBytes {
		s, truncated = s[:maxBytes], true
	}
	if truncated {
		s += "\n[output truncated]"
	}
	return s, exit, nil
}

// Close terminates the sandbox. Safe to call more than once.
func (b *Box) Close() error {
	if b == nil || b.ID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := b.c.Sandboxes.Terminate(ctx, b.ID)
	if errors.Is(err, render.ErrSandboxNotFound) {
		err = nil
	}
	return err
}

// Quote single-quotes s for bash.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
