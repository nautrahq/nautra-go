// SPDX-License-Identifier: Apache-2.0

// Package nautra runs Linux programs (arm64) and WebAssembly with exactly what they are given.
//
//	box := nautra.Box{Image: "docker.io/library/python:3.13-alpine"}
//	result, err := box.Run(ctx, "python3", "-c", "print(6 * 7)")
//
// It runs the nautra program, which has to be installed: https://nautrahq.github.io/nautra/get-started/install/
package nautra

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrNotFound says that there is no nautra to run.
	ErrNotFound = errors.New("nautra is not installed: see https://nautrahq.github.io/nautra/get-started/install/, or say where it is with NAUTRA_BIN")
	// ErrTerminated says that the run was ended by [Process.Terminate].
	ErrTerminated = errors.New("nautra: terminated")
)

// RefusedError says that nautra refused the run or could not start it.
type RefusedError struct {
	Message string // nautra's own words
}

func (e *RefusedError) Error() string { return "nautra: " + e.Message }

// Box is what a program runs in: an image and the grants. Without a grant there is no directory, no network and no
// variable. A Box may be used by several goroutines at once, as long as none changes it.
type Box struct {
	// Image is a Linux image such as docker.io/library/python:3.13-alpine, fetched when it is not stored yet.
	// With Wasm, it is a .wasm file or an image of one.
	Image string
	Wasm  bool

	Env     map[string]string
	Volumes []Volume

	// Network holds the destinations that can be reached, as "host:port". A name does not lead to this machine or a
	// private network unless its address is given too: "wiki.internal:80" and "10.0.0.7:80". From a Linux image only
	// HTTP and HTTPS leave, and only to names. In the box, localhost is the box.
	Network []string
	Secrets []Secret

	// MemoryMiB is the most memory the program may use, if not 0.
	MemoryMiB int

	// Timeout is the most a run may take, if not 0, not counting the time to fetch the image. The first run with one on a
	// machine may spend a few seconds of it compiling nautra's kernel.
	Timeout time.Duration
	Workdir string

	// MaxOutput is how many bytes of Stdout, and as many of Stderr, a [Result] holds, if not 0. The program goes on, and
	// what it writes beyond that is let go. Without it a program that never stops writing fills this process's memory.
	MaxOutput int

	// Stdin is what [Box.Run] gives the program to read. Nil is nothing. A read that is under way when the program ends
	// is left to itself.
	Stdin io.Reader

	// Binary is the nautra to run. If empty, it is $NAUTRA_BIN, or else the one on PATH.
	Binary string
}

// Volume is a directory of this machine, where the program sees it. It is only to be read, unless Writable.
type Volume struct {
	Host, Guest string
	Writable    bool
}

// Secret is a value put on HTTPS requests to Host only, which may end with a port. The program finds a placeholder in
// the variable Name, never the value.
type Secret struct {
	Name, Host, Value string
}

// String leaves the value out.
func (s Secret) String() string { return s.Name + "@" + s.Host }

// GoString leaves the value out.
func (s Secret) GoString() string { return fmt.Sprintf("nautra.Secret{%q, %q, …}", s.Name, s.Host) }

// Refusal is something the program tried and was not allowed to do, or an address of a name that was left out.
type Refusal struct {
	Kind   string // "lookup", "socket" or "http", among others
	Target string // a name or an address
	Port   int
	Reason string
}

// Result is how a program ended. An exit code other than 0 is no error.
type Result struct {
	ExitCode int
	Stdout   []byte // what it wrote; of a [Process], what was not read of it
	Stderr   []byte
	TimedOut bool // whether the box's Timeout ended it. The exit code is then 124.
	Refusals []Refusal

	Truncated bool // whether it wrote more than MaxOutput
	Usage     Usage
}

// Usage is what a program used, as nautra measured it. Nautra's own work, such as translating a Linux program, is not in it.
type Usage struct {
	CPU        time.Duration // of the thread that ran it
	Wall       time.Duration // with compiling or loading it: what Timeout counts
	MemoryPeak int64         // the most bytes it held at once. A Linux program's kernel is in it, so it may be more than MemoryMiB.
}

// Run runs a program to its end and collects what it wrote. When ctx is done it ends the program and returns ctx's error.
func (b Box) Run(ctx context.Context, arguments ...string) (*Result, error) {
	r, err := b.prepare(arguments)
	if err != nil {
		return nil, err
	}
	defer r.close()
	out, errs := head{most: b.MaxOutput}, head{most: b.MaxOutput}
	cmd := r.command(ctx)
	cmd.Stdout, cmd.Stderr = &out, &errs
	var stdin io.WriteCloser
	if b.Stdin != nil {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, fmt.Errorf("nautra: %w", err)
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("nautra: %w", err)
	}
	if b.Stdin != nil {
		go func() { // exec would wait for a reader that never ends, though the program has
			_, _ = io.Copy(stdin, b.Stdin) // the program need not read everything
			_ = stdin.Close()
		}()
	}
	waited := cmd.Wait()
	if err := ctx.Err(); err != nil && !cmd.ProcessState.Success() {
		return nil, err
	}
	result, err := r.result(cmd.ProcessState, waited, errs.Bytes())
	if err != nil {
		return nil, err
	}
	result.Stdout, result.Stderr, result.Truncated = out.Bytes(), errs.Bytes(), out.more || errs.more
	return result, nil
}

// head keeps the first of what is written to it: all of it, if most is 0.
type head struct {
	bytes.Buffer
	most int
	more bool // there was more
}

func (h *head) Write(b []byte) (int, error) {
	n := len(b)
	if h.most > 0 && n > h.most-h.Len() {
		b, h.more = b[:h.most-h.Len()], true
	}
	h.Buffer.Write(b)
	return n, nil
}

// ReadFrom takes the place of the buffer's own, which would keep all of it.
func (h *head) ReadFrom(r io.Reader) (int64, error) { return io.Copy(writer{h}, r) }

type writer struct{ io.Writer }

var (
	name = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// A secret's value goes to nautra in its own environment, so it may not take the place of what nautra or the system reads there.
	taken = regexp.MustCompile(`^(HOME|PATH|TMPDIR|NAUTRA_.*|LD_.*|DYLD_.*)$`)
)

// options is what the grants are on nautra's command line, apart from the variables.
func (b Box) options() ([]string, error) {
	if b.Image == "" || strings.HasPrefix(b.Image, "-") {
		return nil, fmt.Errorf("nautra: not an image: %q", b.Image)
	}
	var options []string
	if !b.Wasm {
		options = append(options, "--linux")
	}
	variable := func(n, value string) error {
		if !name.MatchString(n) {
			return fmt.Errorf("nautra: not the name of a variable: %q", n)
		}
		if strings.Contains(value, "\x00") {
			return fmt.Errorf("nautra: the value of %s has a NUL in it", n)
		}
		return nil
	}
	for n, value := range b.Env {
		if err := variable(n, value); err != nil {
			return nil, err
		}
	}
	for _, v := range b.Volumes {
		host, err := filepath.Abs(v.Host)
		if err != nil {
			return nil, err
		}
		if strings.Contains(host, ":") || strings.Contains(v.Guest, ":") || !strings.HasPrefix(v.Guest, "/") {
			return nil, fmt.Errorf("nautra: cannot mount %q at %q: the place in the box is absolute, and neither path has a colon", host, v.Guest)
		}
		option := "--volume=" + host + ":" + v.Guest
		if !v.Writable {
			option += ":ro"
		}
		options = append(options, option)
	}
	for _, to := range b.Network {
		if to == "" {
			return nil, errors.New("nautra: an empty destination")
		}
		options = append(options, "--allow-net="+to)
	}
	for _, s := range b.Secrets {
		if err := variable(s.Name, s.Value); err != nil {
			return nil, err
		}
		if taken.MatchString(s.Name) {
			return nil, fmt.Errorf("nautra: a secret cannot be named %s", s.Name)
		}
		options = append(options, "--secret="+s.Name+"@"+s.Host)
	}
	if b.MemoryMiB < 0 || b.Timeout < 0 || b.MaxOutput < 0 {
		return nil, errors.New("nautra: MemoryMiB, Timeout and MaxOutput are not less than 0")
	}
	if b.MemoryMiB > 0 {
		options = append(options, fmt.Sprintf("--memory=%dm", b.MemoryMiB))
	}
	if b.Timeout > 0 {
		options = append(options, fmt.Sprintf("--timeout=%dms", int64(math.Ceil(b.Timeout.Seconds()*1000))))
	}
	if b.Workdir != "" {
		options = append(options, "--workdir="+b.Workdir)
	}
	return options, nil
}
