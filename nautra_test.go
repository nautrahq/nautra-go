// SPDX-License-Identifier: Apache-2.0

package nautra_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nautrahq/nautra-go"
)

const image = "mirror.gcr.io/library/busybox:1.37"

func TestMain(m *testing.M) {
	for _, timeout := range []time.Duration{time.Minute, 0} { // fetches the image, and compiles the kernel as a run with and without a deadline has it
		if _, err := (nautra.Box{Image: image, Timeout: timeout}).Run(context.Background(), "true"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func sh(t *testing.T, box nautra.Box, script string) *nautra.Result {
	t.Helper()
	box.Image = image
	r, err := box.Run(t.Context(), "sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func equal[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestGivesVariablesAsTheyAre(t *testing.T) {
	env := map[string]string{"PLAIN": "nautra", "ODD": " a \"b\" $HOME #c ", "EMPTY": "", "LINES": "one\ntwo\r\n", "KANJI": "潮"}
	var script, want string
	for k, v := range env {
		script += fmt.Sprintf(`printf "%%s|" "$%s";`, k)
		want += v + "|"
	}
	equal(t, string(sh(t, nautra.Box{Env: env}, script).Stdout), want)
}

func TestGivesTheExitCodeAndStandardError(t *testing.T) {
	r := sh(t, nautra.Box{}, "echo leaving >&2; exit 7")
	equal(t, r.ExitCode, 7)
	equal(t, string(r.Stdout), "")
	equal(t, string(r.Stderr), "leaving\n")
	for _, code := range []int{124, 125} { // nautra's own codes, but the program's here
		equal(t, sh(t, nautra.Box{}, fmt.Sprint("exit ", code)).ExitCode, code)
	}
	r, err := nautra.Box{Image: image}.Run(t.Context(), "/bin/none")
	if err != nil {
		t.Fatal(err)
	}
	equal(t, r.ExitCode, 127)
}

func TestTakesALargeInputWhole(t *testing.T) {
	data := bytes.Repeat([]byte("\x00\xff abc\n"), 400_000)
	if r := sh(t, nautra.Box{Stdin: bytes.NewReader(data)}, "cat"); !bytes.Equal(r.Stdout, data) {
		t.Fatal("not what went in: ", len(r.Stdout))
	}
	equal(t, sh(t, nautra.Box{Stdin: bytes.NewReader(data)}, "true").ExitCode, 0) // and one nobody reads
	open, w := io.Pipe()
	defer w.Close()
	equal(t, sh(t, nautra.Box{Stdin: open}, "exit 3").ExitCode, 3) // and one that never ends
}

func TestTalksWhileItRuns(t *testing.T) {
	p, err := nautra.Box{Image: image}.Start(t.Context(), "sh", "-c", `while read l; do echo "<$l>"; done`)
	if err != nil {
		t.Fatal(err)
	}
	output := bufio.NewReader(p.Stdout)
	for _, word := range []string{"one\n", "two\n"} {
		if _, err := io.WriteString(p.Stdin, word); err != nil {
			t.Fatal(err)
		}
		line, err := output.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		equal(t, line, "<"+strings.TrimSpace(word)+">\n")
	}
	p.Stdin.Close()
	r, err := p.Wait()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, r.ExitCode, 0)
}

func TestWaitTakesWhatWasNotRead(t *testing.T) {
	start := func(arguments ...string) *nautra.Process {
		t.Helper()
		p, err := nautra.Box{Image: image}.Start(t.Context(), arguments...)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	wait := func(p *nautra.Process) *nautra.Result {
		t.Helper()
		r, err := p.Wait()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := wait(start("sh", "-c", "cat; head -c 1000000 /dev/zero; head -c 1000000 /dev/zero >&2")) // and closes the input
	equal(t, len(r.Stdout), 1_000_000)
	equal(t, len(r.Stderr), 1_000_000)
	p := start("sh", "-c", "exit 5")
	if _, err := io.ReadAll(p.Stdout); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	p.Terminate() // too late
	equal(t, wait(p).ExitCode, 5)
}

func TestMountsToReadUnlessSaid(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "f"), []byte("here"), 0o600); err != nil {
		t.Fatal(err)
	}
	equal(t, string(sh(t, nautra.Box{Volumes: []nautra.Volume{{Host: d, Guest: "/data"}}, Workdir: "/data"}, "cat f; echo x > new").Stdout), "here")
	if _, err := os.Stat(filepath.Join(d, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("it was written to: ", err)
	}
	sh(t, nautra.Box{Volumes: []nautra.Volume{{Host: d, Guest: "/data", Writable: true}}}, "echo x > /data/new")
	written, _ := os.ReadFile(filepath.Join(d, "new"))
	equal(t, string(written), "x\n")
}

func TestEndsAtItsDeadline(t *testing.T) {
	r := sh(t, nautra.Box{Timeout: 500 * time.Millisecond}, "echo a; sleep 20")
	equal(t, r.ExitCode, 124)
	equal(t, r.TimedOut, true)
	equal(t, string(r.Stdout), "a\n")
}

func TestHoldsNoMoreOutputThanItIsTold(t *testing.T) {
	const write = "head -c 5000000 /dev/zero; head -c 10 /dev/zero >&2; exit 3"
	box := nautra.Box{Image: image, MaxOutput: 1000}
	r := sh(t, box, write)
	equal(t, len(r.Stdout), 1000)
	equal(t, len(r.Stderr), 10)
	equal(t, r.Truncated, true)
	equal(t, r.ExitCode, 3) // it went on to its end
	p, err := box.Start(t.Context(), "sh", "-c", write)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = p.Wait(); err != nil {
		t.Fatal(err)
	}
	equal(t, len(r.Stdout), 1000)
	equal(t, r.Truncated, true)
	r = sh(t, box, "head -c 1000 /dev/zero")
	equal(t, len(r.Stdout), 1000)
	equal(t, r.Truncated, false)
}

func TestSaysWhatWasUsed(t *testing.T) {
	r := sh(t, nautra.Box{}, "i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done")
	if u := r.Usage; u.CPU < 10*time.Millisecond || u.Wall < u.CPU || u.MemoryPeak < 1<<20 {
		t.Fatalf("%+v", u)
	}
}

func TestGivesNautraOnlyTheVariablesItReads(t *testing.T) {
	said := filepath.Join(t.TempDir(), "said")
	binary := filepath.Join(t.TempDir(), "nautra")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nenv > "+said+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_PASSWORD", "kept here")
	t.Setenv("NAUTRA_NO_CACHE", "1")
	_, _ = nautra.Box{Image: image, Binary: binary, Secrets: []nautra.Secret{{Name: "TOKEN", Host: "a.example", Value: "given"}}}.Run(t.Context(), "true")
	data, err := os.ReadFile(said)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(data); strings.Contains(s, "kept here") || !strings.Contains(s, "NAUTRA_NO_CACHE=1") || !strings.Contains(s, "TOKEN=given") || !strings.Contains(s, "HOME=") {
		t.Fatal(s)
	}
}

func TestSaysWhyARunIsRefused(t *testing.T) {
	refused := func(err error) string {
		t.Helper()
		var e *nautra.RefusedError
		if !errors.As(err, &e) {
			t.Fatalf("not refused: %v", err)
		}
		return e.Message
	}
	box := nautra.Box{Image: image, Volumes: []nautra.Volume{{Host: "/nowhere", Guest: "/data"}}}
	_, err := box.Run(t.Context(), "true")
	if m := refused(err); !strings.Contains(m, "/nowhere") {
		t.Fatal(m)
	}
	p, err := box.Start(t.Context(), "true")
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Wait()
	if m := refused(err); !strings.Contains(m, "/nowhere") {
		t.Fatal(m)
	}
	_, err = nautra.Box{Image: "/nowhere.wasm", Wasm: true}.Run(t.Context())
	refused(err)
}

func TestReachesOnlyWhatItIsGranted(t *testing.T) {
	r := sh(t, nautra.Box{}, "wget -qO- http://example.com/")
	equal(t, r.ExitCode, 1)
	if !slices.ContainsFunc(r.Refusals, func(x nautra.Refusal) bool { return x.Kind == "lookup" && x.Target == "example.com" }) {
		t.Fatal(r.Refusals)
	}
	var mu sync.Mutex
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Header.Get("Authorization"))
		fmt.Fprintln(w, "pong")
	}))
	defer server.Close()
	t.Setenv("NAUTRA_TEST_RESOLVE", "inside.test=127.0.0.1") // nautra's own hook for tests
	address := strings.TrimPrefix(server.URL, "http://")
	name := strings.Replace(address, "127.0.0.1", "inside.test", 1)
	fetch := `wget -qO- --header "Authorization: $TOKEN" http://` + name + "/"
	equal(t, string(sh(t, nautra.Box{Network: []string{name, address}, Env: map[string]string{"TOKEN": "a"}}, fetch).Stdout), "pong\n")
	if sh(t, nautra.Box{Network: []string{name}}, fetch).ExitCode == 0 {
		t.Fatal("a name alone led to this machine")
	}
	// the program does not hold a secret, and it does not go out unencrypted
	secret := nautra.Secret{Name: "TOKEN", Host: name, Value: "the value"}
	r = sh(t, nautra.Box{Network: []string{name, address}, Secrets: []nautra.Secret{secret}}, "echo $TOKEN; "+fetch)
	if out := string(r.Stdout); !strings.HasPrefix(out, "nautra-secret-") || strings.Contains(out, "pong") {
		t.Fatal(out)
	}
	if last := r.Refusals[len(r.Refusals)-1]; !strings.Contains(last.Reason, "unencrypted") {
		t.Fatal(last)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"a"}) {
		t.Fatal(seen)
	}
	if s := fmt.Sprintf("%v %+v %#v", secret, []nautra.Secret{secret}, secret); strings.Contains(s, "the value") {
		t.Fatal(s)
	}
}

func TestCanBeEndedAndRunsSeveralAtOnce(t *testing.T) {
	held, err := nautra.Box{Image: image}.Start(t.Context(), "sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for n := range 16 {
		group.Add(1)
		go func() {
			defer group.Done()
			r, err := nautra.Box{Image: image}.Run(t.Context(), "sh", "-c", fmt.Sprint("exit ", n))
			if err != nil || r.ExitCode != n {
				t.Error(n, r, err)
			}
		}()
	}
	group.Wait()
	held.Terminate()
	if _, err := held.Wait(); !errors.Is(err, nautra.ErrTerminated) {
		t.Fatal(err)
	}
}

func TestEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := (nautra.Box{Image: image}).Run(ctx, "sleep", "60"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatal(took)
	}
}

func TestLeavesNothingBehind(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	sh(t, nautra.Box{Env: map[string]string{"A": "b"}}, "exit 1")
	p, err := nautra.Box{Image: image}.Start(t.Context(), "sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	p.Terminate()
	_, _ = p.Wait()
	if left, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "nautra-*")); len(left) > 0 {
		t.Fatal(left)
	}
}

func TestSaysWhatIsWrong(t *testing.T) {
	for _, wrong := range []nautra.Box{
		{}, {Image: "--privileged"}, {Image: image, Env: map[string]string{"A B": "c"}}, {Image: image, Env: map[string]string{"A": "\x00"}},
		{Image: image, Volumes: []nautra.Volume{{Host: "/a", Guest: "/b:rw"}}}, {Image: image, Volumes: []nautra.Volume{{Host: "/a", Guest: "b"}}},
		{Image: image, Network: []string{""}}, {Image: image, Secrets: []nautra.Secret{{Name: "NAUTRA_HOME", Host: "a.example", Value: "x"}}},
		{Image: image, MemoryMiB: -1}, {Image: image, MaxOutput: -1}, {Image: image, Timeout: -1},
	} {
		var refused *nautra.RefusedError
		if _, err := wrong.Run(t.Context(), "true"); err == nil || errors.As(err, &refused) {
			t.Errorf("%+v: %v", wrong, err)
		}
	}
	if _, err := (nautra.Box{Image: image, Binary: "/nowhere/nautra"}).Run(t.Context(), "true"); !errors.Is(err, nautra.ErrNotFound) {
		t.Fatal(err)
	}
}
