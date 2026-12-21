// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	driver "latere.ai/x/cella/runtime"
)

// execOpts is one command in one container. An empty container is the
// workload's, so every call that does not name one addresses the sandbox
// itself and only the desktop's own commands reach the display container.
// tty runs the command under a terminal, whose one output stream is stdout;
// window is that terminal's size queue, read by the executor until it
// answers nil.
type execOpts struct {
	argv      []string
	stdin     bool
	tty       bool
	window    remotecommand.TerminalSizeQueue
	container string
}

// name is the container the command runs in.
func (o execOpts) name() string {
	if o.container == "" {
		return Container
	}
	return o.container
}

// streamer opens the exec subresource. It is an interface because the stream
// is the one part of this driver that needs a live API server: everything
// around it is exercised against a client double.
type streamer interface {
	stream(ctx context.Context, pod string, o execOpts, stdin io.Reader, stdout, stderr io.Writer) error
}

// spdy runs the command over the cluster's remote command protocol: a
// WebSocket stream where the API server offers one, and the older upgrade
// where it does not. The API server authorizes the WebSocket's GET as get on
// pods/exec, and from Kubernetes 1.35 as create as well, and the upgrade's
// POST as create, so the verb table names both.
type spdy struct {
	cfg       *rest.Config
	cs        kubernetes.Interface
	namespace string
}

func (s *spdy) stream(ctx context.Context, pod string, o execOpts, stdin io.Reader, stdout, stderr io.Writer) error {
	req := s.cs.CoreV1().RESTClient().Post().
		Resource("pods").Name(pod).Namespace(s.namespace).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: o.name(), Command: o.argv,
			Stdin: o.stdin, Stdout: stdout != nil, Stderr: stderr != nil, TTY: o.tty,
		}, scheme.ParameterCodec)
	upgrade, err := remotecommand.NewSPDYExecutor(s.cfg, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("exec upgrade: %w", err)
	}
	socket, err := remotecommand.NewWebSocketExecutor(s.cfg, "GET", req.URL().String())
	if err != nil {
		return fmt.Errorf("exec websocket: %w", err)
	}
	exec, err := remotecommand.NewFallbackExecutor(socket, upgrade, httpstream.IsUpgradeFailure)
	if err != nil {
		return fmt.Errorf("exec executor: %w", err)
	}
	return exec.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdin: stdin, Stdout: stdout, Stderr: stderr, Tty: o.tty, TerminalSizeQueue: o.window,
	})
}

// execution is one running command. Both streams are pipes, so the caller
// reads the first byte while the command is still writing. Under a terminal
// stderr is at its end from the first read, because a terminal has one
// stream.
type execution struct {
	stdout, stderr *io.PipeReader
	cancel         context.CancelFunc
	done           chan struct{}
	code           int
	err            error
	once           sync.Once
}

func (e *execution) Stdout() io.Reader { return e.stdout }
func (e *execution) Stderr() io.Reader { return e.stderr }

func (e *execution) Wait(ctx context.Context) (int, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-e.done:
		return e.code, e.err
	}
}

func (e *execution) Close() error {
	e.once.Do(func() {
		e.cancel()
		_ = e.stdout.Close()
		_ = e.stderr.Close()
	})
	return nil
}

// Exec runs one command in the sandbox's container. The exec subresource
// carries neither an environment nor a working directory, so the sandbox's own
// environment, the request's, and the directory are wrapped around the argv.
// Stdin is copied into the command and ends its input where the reader ends;
// TTY runs the command under a terminal.
func (d *Driver) Exec(ctx context.Context, id string, req driver.ExecRequest) (driver.Exec, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Command) == 0 || req.Timeout < 0 {
		return nil, fmt.Errorf("%w: a command is required", driver.ErrInvalid)
	}
	pvc, pod, err := d.runningClaim(ctx, id)
	if err != nil {
		return nil, err
	}
	spec, data, err := d.fullSpec(ctx, id, pvc)
	if err != nil {
		return nil, err
	}
	o := execOpts{argv: wrapped(spec, startedWith(pod, id, data), req.Command, req.Env, req.Workdir), stdin: req.Stdin != nil, tty: req.TTY}
	return d.launch(ctx, objectName(id), o, req.Stdin, req.Timeout, nil)
}

// wrapped is argv as the exec subresource runs it in one sandbox: the
// sandbox's environment with the request's over it, sorted, and the working
// directory, the request's or else the sandbox's.
//
// A command inherits the environment its container started with, so a
// variable of the sandbox's that the container holds at the same value,
// which is every one an update since the start has not changed, is not
// repeated on the argv: the exec request then carries none of the
// sandbox's own values in the common case and the command sees the same
// environment. held is that start environment as startedWith read it. The
// request's own variables are always on the argv; they have no other way in.
//
// The gateway's variables hold its credential, so the ones the container
// started without, which is an adopted sandbox's, are read from gatewayFile
// and never put on the argv.
func wrapped(spec driver.CreateSpec, held map[string]string, argv []string, env map[string]string, workdir string) []string {
	gateway := egressEnv(nil, spec.Egress)
	environment, fromFile := map[string]string{}, false
	for name, value := range egressEnv(spec.Env, spec.Egress) {
		if have, ok := held[name]; ok && have == value {
			continue
		}
		if _, ok := gateway[name]; ok {
			fromFile = true
			continue
		}
		environment[name] = value
	}
	maps.Copy(environment, env)
	if workdir == "" {
		workdir = spec.Workdir
	}
	if workdir == "" {
		workdir = workspacePath(spec)
	}
	argv = wrapArgv(argv, environment, workdir)
	if fromFile {
		argv = append([]string{"sh", "-c", `[ ! -r "$0" ] || . "$0"; exec "$@"`, gatewayFile}, argv...)
	}
	return argv
}

// runningClaim is the read every execution path shares: the sandbox exists,
// it has a Pod, and the Pod is running. A command reads the sandbox's
// environment through fullSpec over the claim it returns and what the Pod
// started with; the desktop reads the record alone.
func (d *Driver) runningClaim(ctx context.Context, id string) (*corev1.PersistentVolumeClaim, *corev1.Pod, error) {
	pvc, err := d.getClaim(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	pod, err := d.getPod(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if pod == nil || pod.DeletionTimestamp != nil {
		return nil, nil, driver.ErrNotRunning
	}
	if _, _, ended := terminated(pod); ended {
		return nil, nil, driver.ErrNotRunning
	}
	if !started(pod) {
		return nil, nil, startingErr(pod)
	}
	return pvc, pod, nil
}

// startingErr is the answer for a sandbox whose Pod exists and whose workload
// container is not running yet, with what the Pod is waiting for. A Pod that
// failed before the container ran, an evicted one among them, is not starting.
func startingErr(pod *corev1.Pod) error {
	if pod.Status.Phase == corev1.PodFailed {
		return fmt.Errorf("%w: the sandbox's pod failed: %s", driver.ErrNotRunning, pod.Status.Reason)
	}
	if reason := waiting(pod); reason != "" {
		return fmt.Errorf("%w: the sandbox is starting: %s", driver.ErrNotRunning, reason)
	}
	return fmt.Errorf("%w: the sandbox is starting", driver.ErrNotRunning)
}

// start runs one command with no input and hands back its streams.
func (d *Driver) start(ctx context.Context, pod string, o execOpts, timeout time.Duration) (driver.Exec, error) {
	return d.launch(ctx, pod, o, nil, timeout, nil)
}

// launch runs one command and hands back its streams. A timeout and the
// caller's cancellation both reach Wait as the context error, so a caller
// tells a command that failed from one that never finished. ended runs once
// the exec is over and before Wait answers, so what a caller holds open for
// the exec (a terminal's input, its size queue) is released with it.
func (d *Driver) launch(ctx context.Context, pod string, o execOpts, stdin io.Reader, timeout time.Duration, ended func()) (*execution, error) {
	if d.stream == nil {
		return nil, fmt.Errorf("%w: this driver was built without a cluster connection", driver.ErrUnsupported)
	}
	runctx, cancel := context.WithCancel(ctx)
	if timeout > 0 {
		cancel()
		runctx, cancel = context.WithTimeout(ctx, timeout)
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	var stderr io.Writer = errW
	if o.tty {
		// A terminal carries one stream: the exec asks for no stderr, and the
		// caller's is at its end from the first read.
		stderr = nil
		_ = errW.Close()
	}
	e := &execution{stdout: outR, stderr: errR, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(e.done)
		err := d.stream.stream(runctx, pod, o, stdin, outW, stderr)
		switch {
		case runctx.Err() != nil:
			e.err = runctx.Err()
		case err != nil:
			if code, ok := exitCode(err); ok {
				e.code = code
			} else {
				e.err = err
			}
		}
		_ = outW.Close()
		_ = errW.Close()
		if ended != nil {
			ended()
		}
		cancel()
	}()
	return e, nil
}

// exitCode reads the command's status out of the cluster's error.
func exitCode(err error) (int, bool) {
	var coded interface{ ExitStatus() int }
	if errors.As(err, &coded) {
		return coded.ExitStatus(), true
	}
	return 0, false
}

// wrapArgv puts the environment and the working directory in front of the
// command, the way a shell would: the subresource offers no field for either.
func wrapArgv(argv []string, environment map[string]string, workdir string) []string {
	if len(environment) == 0 && workdir == "" {
		return argv
	}
	out := append([]string{"env"}, sortedEnv(environment)...)
	if workdir == "" {
		return append(out, argv...)
	}
	out = append(out, "sh", "-c", `cd "$0" && exec "$@"`, workdir)
	return append(out, argv...)
}
