// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	driver "latere.ai/x/cella/runtime"
	"latere.ai/x/cella/runtime/remote"
	"latere.ai/x/cella/runtime/runtimetest"
)

// talkingDriver runs one command that writes until its output is closed, as
// a container's does: each write waits for a reader.
type talkingDriver struct {
	runtimetest.Nop
	talks *talkingExec
}

func (d talkingDriver) Exec(context.Context, string, driver.ExecRequest) (driver.Exec, error) {
	go func() {
		for {
			if _, err := io.WriteString(d.talks.out, "more"); err != nil {
				_ = d.talks.errOut.Close()
				return
			}
		}
	}()
	return d.talks, nil
}

type talkingExec struct {
	stdout, stderr *io.PipeReader
	out, errOut    *io.PipeWriter
}

func (e *talkingExec) Stdout() io.Reader { return e.stdout }
func (e *talkingExec) Stderr() io.Reader { return e.stderr }
func (e *talkingExec) Close() error      { return e.stdout.Close() }
func (e *talkingExec) Wait(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// leftSink is an operation whose caller has gone: no output is taken.
type leftSink struct{ recordingSink }

func (s *leftSink) Writer(byte) io.WriteCloser { return leftWriter{} }

type leftWriter struct{ nopWriter }

func (leftWriter) Write([]byte) (int, error) { return 0, remote.ErrLinkClosed }

// TestAnExecEndsWithItsCaller: a command whose caller left, with output
// nobody reads, is closed and its operation ends, so the worker is free to
// stop or to connect again.
func TestAnExecEndsWithItsCaller(t *testing.T) {
	talks := &talkingExec{}
	talks.stdout, talks.out = io.Pipe()
	talks.stderr, talks.errOut = io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		_, err := remote.Execute(ctx, talkingDriver{talks: talks}, remote.OpExec,
			remote.Request{ID: "sbx_1", Exec: &remote.ExecRequest{Command: []string{"yes"}}}, &leftSink{})
		ended <- err
	}()
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the operation ended with %v, want the caller's cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the operation waits on output nobody reads")
	}
}
