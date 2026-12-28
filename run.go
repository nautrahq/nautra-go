// SPDX-License-Identifier: Apache-2.0

package nautra

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// run is one run's command line, and the private directory with its variables and its audit record.
type run struct {
	directory, audit string
	line, env        []string
}

func (b Box) binary() (string, error) {
	named := b.Binary
	if named == "" {
		named = os.Getenv("NAUTRA_BIN")
	}
	if named == "" {
		if found, err := exec.LookPath("nautra"); err == nil {
			return found, nil
		}
		return "", ErrNotFound
	}
	found, err := exec.LookPath(named)
	if err != nil {
		return "", fmt.Errorf("%w (%w)", ErrNotFound, err)
	}
	return filepath.Abs(found)
}

func (b Box) prepare(arguments []string) (_ *run, err error) {
	options, err := b.options()
	if err != nil {
		return nil, err
	}
	binary, err := b.binary()
	if err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp("", "nautra-") // for this user alone
	if err != nil {
		return nil, err
	}
	r := &run{directory: directory, audit: filepath.Join(directory, "audit.jsonl"), env: environment()}
	defer func() {
		if err != nil {
			r.close()
		}
	}()
	for _, s := range b.Secrets {
		r.env = append(r.env, s.Name+"="+s.Value)
	}
	r.line = append([]string{binary, "run", "--quiet", "--interactive", "--audit=" + r.audit}, options...)
	// Other users of the machine can read a command line, so the variables go by a file. It cannot say a line break, or a space at the end.
	var file strings.Builder
	for name, value := range b.Env {
		if value == strings.TrimSpace(value) && !strings.ContainsAny(value, "\r\n") {
			file.WriteString(name + "=" + value + "\n")
		} else {
			r.line = append(r.line, "--env="+name+"="+value)
		}
	}
	if file.Len() > 0 {
		path := filepath.Join(directory, "env")
		if err := os.WriteFile(path, []byte(file.String()), 0o600); err != nil {
			return nil, err
		}
		r.line = append(r.line, "--env-file="+path)
	}
	r.line = slices.Concat(r.line, []string{b.Image}, arguments)
	return r, nil
}

// environment is what nautra itself reads of this process's variables. The others stay here: they may be secrets, and
// nautra has no use for them.
func environment() []string {
	return slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return !slices.Contains([]string{"HOME", "PATH", "TMPDIR"}, name) && !strings.HasPrefix(name, "NAUTRA_")
	})
}

func (r *run) command(ctx context.Context) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.line[0], r.line[1:]...)
	cmd.Env = r.env
	return cmd
}

// result says how the program ended, from the audit record: the program may exit with any of nautra's own codes.
func (r *run) result(state *os.ProcessState, waited error, stderr []byte) (*Result, error) {
	var exit *exec.ExitError
	if waited != nil && !errors.As(waited, &exit) {
		return nil, fmt.Errorf("nautra: %w", waited)
	}
	record, err := os.ReadFile(r.audit)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("nautra: %w", err)
	}
	result, ran := &Result{ExitCode: state.ExitCode()}, false
	for line := range bytes.Lines(record) {
		var e struct {
			Kind, Decision, Name, Host, Address, Path, Reason string
			Port                                              int
			TimeoutHit                                        bool  `json:"timeout_hit"`
			CPU                                               int64 `json:"cpu_us"`
			Wall                                              int64 `json:"wall_us"`
			MemoryPeak                                        int64 `json:"memory_peak_bytes"`
		}
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("nautra: its audit record: %w", err)
		}
		if e.Kind == "run" {
			ran, result.TimedOut = e.Decision != "deny", e.TimeoutHit
			result.Usage = Usage{time.Duration(e.CPU) * time.Microsecond, time.Duration(e.Wall) * time.Microsecond, e.MemoryPeak}
		} else if e.Decision == "deny" {
			target := ""
			for _, t := range []string{e.Name, e.Host, e.Address, e.Path} {
				if target == "" {
					target = t
				}
			}
			result.Refusals = append(result.Refusals, Refusal{e.Kind, target, e.Port, e.Reason})
		}
	}
	if !ran {
		return nil, &RefusedError{why(state, stderr)}
	}
	return result, nil
}

func why(state *os.ProcessState, stderr []byte) string {
	var said []string
	for lines := bufio.NewScanner(bytes.NewReader(stderr)); lines.Scan(); {
		if line, ok := strings.CutPrefix(lines.Text(), "nautra: "); ok {
			said = append(said, line)
		}
	}
	if len(said) > 0 {
		return strings.Join(said, "\n")
	}
	if text := strings.TrimSpace(string(stderr)); text != "" {
		return text
	}
	return "ended with " + state.String()
}

func (r *run) close() { _ = os.RemoveAll(r.directory) }
