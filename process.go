// SPDX-License-Identifier: Apache-2.0

package nautra

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"sync/atomic"
)

// Process is a running program. Read Stdout and Stderr as it writes them; what is not read may hold it up until
// [Process.Wait].
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.Reader
	Stderr io.Reader

	ctx        context.Context
	cmd        *exec.Cmd
	run        *run
	most       int
	said       *tail // the end of Stderr, where nautra says why it refused the run
	terminated atomic.Bool
	wait       func() (*Result, error)
}

// Start starts a program and returns at once. Its input stays open until Stdin is closed; the box's own Stdin is not
// used. When ctx is done the program is ended. Call [Process.Wait] in the end, also after [Process.Terminate].
func (b Box) Start(ctx context.Context, arguments ...string) (*Process, error) {
	r, err := b.prepare(arguments)
	if err != nil {
		return nil, err
	}
	p := &Process{ctx: ctx, run: r, most: b.MaxOutput, cmd: r.command(ctx), said: &tail{}}
	p.wait = sync.OnceValues(p.end)
	if err := p.start(); err != nil {
		r.close()
		return nil, fmt.Errorf("nautra: %w", err)
	}
	return p, nil
}

func (p *Process) start() (err error) {
	if p.Stdin, err = p.cmd.StdinPipe(); err != nil {
		return err
	}
	if p.Stdout, err = p.cmd.StdoutPipe(); err != nil {
		return err
	}
	stderr, err := p.cmd.StderrPipe()
	if err != nil {
		return err
	}
	p.Stderr = io.TeeReader(stderr, p.said)
	return p.cmd.Start()
}

// Wait closes Stdin and waits for the program's end. The result holds what was not read of Stdout and Stderr, so nothing
// else may be reading them, or writing to Stdin, by now.
func (p *Process) Wait() (*Result, error) { return p.wait() }

func (p *Process) end() (*Result, error) {
	defer p.run.close()
	_ = p.Stdin.Close()
	out, errs := head{most: p.most}, head{most: p.most}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = out.ReadFrom(p.Stdout)
	}()
	_, _ = errs.ReadFrom(p.Stderr)
	<-read
	waited := p.cmd.Wait()
	// It may have ended by itself just before.
	if p.terminated.Load() && !p.cmd.ProcessState.Exited() {
		return nil, ErrTerminated
	}
	if err := p.ctx.Err(); err != nil && !p.cmd.ProcessState.Success() {
		return nil, err
	}
	result, err := p.run.result(p.cmd.ProcessState, waited, p.said.Bytes())
	if err != nil {
		return nil, err
	}
	result.Stdout, result.Stderr, result.Truncated = out.Bytes(), errs.Bytes(), out.more || errs.more
	return result, nil
}

// Terminate ends the program now, if it still runs. [Process.Wait] then returns [ErrTerminated].
func (p *Process) Terminate() {
	p.terminated.Store(true)
	_ = p.cmd.Process.Kill()
}

// tail keeps the last of what is written to it.
type tail struct{ bytes.Buffer }

const kept = 64 << 10

func (t *tail) Write(b []byte) (int, error) {
	n := len(b)
	t.Buffer.Write(b[max(0, n-kept):])
	t.Next(max(0, t.Len()-kept))
	return n, nil
}
