package wackyclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/colinrgodsey/wackypub/pkg/stdio"
)

// DefaultWackypubBin is the binary name resolved on PATH when no override is given.
const DefaultWackypubBin = "wackypub"

// reapGrace bounds how long a spawned child is given to exit before it is force-killed,
// so a wedged child can never hold shutdown open indefinitely.
const reapGrace = 5 * time.Second

// Target selects how wackyweb reaches a wackypub AgentService:
//   - Local mode: WorkspaceDir is set (Remote empty) -> spawns "<bin> stdio-serve" in WorkspaceDir.
//   - Remote mode: Remote is set (host:port, wss://.../v1/bridge, or https://.../v1/rpc)
//     -> spawns "<bin> tcp-bridge --remote <Remote> [--token-file <RemoteTokenFile>] ...".
type Target struct {
	WorkspaceDir   string
	Remote         string
	TokenFile      string
	TLS            bool
	TLSCA          string
	TLSFingerprint string
	TLSCert        string
	TLSKey         string
}

// IsRemote reports whether the target connects over a wackypub remote bridge rather than
// a local workspace directory.
func (t Target) IsRemote() bool {
	return t.Remote != ""
}

// CommandArgs returns the exact wackypub CLI arguments for t (never including any secret
// token value directly — only --token-file paths).
func (t Target) CommandArgs() []string {
	if !t.IsRemote() {
		return []string{"stdio-serve"}
	}
	args := []string{"tcp-bridge", "--remote", t.Remote}
	if t.TokenFile != "" {
		args = append(args, "--token-file", t.TokenFile)
	}
	if t.TLS {
		args = append(args, "--tls")
	}
	if t.TLSCA != "" {
		args = append(args, "--tls-ca", t.TLSCA)
	}
	if t.TLSFingerprint != "" {
		args = append(args, "--tls-fingerprint", t.TLSFingerprint)
	}
	if t.TLSCert != "" {
		args = append(args, "--tls-cert", t.TLSCert)
	}
	if t.TLSKey != "" {
		args = append(args, "--tls-key", t.TLSKey)
	}
	return args
}

// ProcessDialer is the grpc.WithContextDialer that makes the stdio child reconnectable:
// every dial attempt (initial connect, transport drop, idle re-entry) spawns a fresh
// wackypub stdio-serve (local) or tcp-bridge (remote) child, so a child death or network
// drop degrades to a transport disconnect that gRPC heals itself.
type ProcessDialer struct {
	mu         sync.Mutex
	bin        string
	target     Target
	lifecycle  context.Context
	activeCmd  *exec.Cmd
	activeConn *stdio.Conn
	closed     bool
}

// NewProcessDialer returns a dialer that spawns bin stdio-serve with CWD wsDir.
func NewProcessDialer(lifecycle context.Context, bin, wsDir string) *ProcessDialer {
	return NewTargetDialer(lifecycle, bin, Target{WorkspaceDir: wsDir})
}

// NewTargetDialer returns a dialer for either a local workspace (stdio-serve) or a
// remote wackypub server (tcp-bridge). The lifecycle context only refuses NEW spawns; a
// running child is ended by its pipes closing, not by context cancellation.
func NewTargetDialer(lifecycle context.Context, bin string, target Target) *ProcessDialer {
	if bin == "" {
		bin = DefaultWackypubBin
	}
	return &ProcessDialer{bin: bin, target: target, lifecycle: lifecycle}
}

func (d *ProcessDialer) command() *exec.Cmd {
	cmd := exec.Command(d.bin, d.target.CommandArgs()...)
	if !d.target.IsRemote() && d.target.WorkspaceDir != "" {
		cmd.Dir = d.target.WorkspaceDir
	}
	cmd.Env = os.Environ()
	return cmd
}

// Dial implements the grpc.WithContextDialer contract. Serialized: pick_first dials one
// subchannel at a time, but the resolver-reset path can re-enter, and two concurrent
// children would leave one holding a live stdin pipe forever.
func (d *ProcessDialer) Dial(ctx context.Context, _ string) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, errors.New("process dialer is closed")
	}
	if d.lifecycle != nil && d.lifecycle.Err() != nil {
		return nil, d.lifecycle.Err()
	}

	// Tear down the previous child if its transport is still open: gRPC normally
	// closes its transport before re-dialing, but the reset path can dial again
	// while the old conn is live.
	if d.activeConn != nil {
		_ = d.activeConn.Close()
		d.activeConn = nil
		d.activeCmd = nil
	}

	cmd := d.command()
	conn, err := stdio.DialCommand(ctx, cmd, reapGrace)
	if err != nil {
		if d.target.IsRemote() {
			return nil, fmt.Errorf("spawning %s tcp-bridge (%s): %w", d.bin, d.target.Remote, err)
		}
		return nil, fmt.Errorf("spawning %s stdio-serve in %s: %w", d.bin, d.target.WorkspaceDir, err)
	}
	if err := ctx.Err(); err != nil {
		// The dial deadline expired mid-spawn: reap the child explicitly so a
		// failed dial leaves no orphan.
		if closeErr := conn.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		return nil, err
	}
	d.activeCmd = cmd
	d.activeConn = conn
	return conn, nil
}

// Close refuses new spawns and reaps the live child. Idempotent.
func (d *ProcessDialer) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	var err error
	if d.activeConn != nil {
		err = d.activeConn.Close()
	}
	d.activeConn = nil
	d.activeCmd = nil
	return err
}
