# nautra-go

Run Linux programs (arm64) and WebAssembly from Go with [Nautra](https://github.com/nautrahq/nautra), with exactly what you grant them. No container daemon, no root, no dependencies.

**Pre-release.** `go get github.com/nautrahq/nautra-go`

```go
box := nautra.Box{
	Image:     "docker.io/library/python:3.13-alpine",
	Volumes:   []nautra.Volume{{Host: "./work", Guest: "/work"}},                          // only to be read
	Network:   []string{"api.example.com:443"},                                            // nothing else can be reached
	Secrets:   []nautra.Secret{{Name: "API_KEY", Host: "api.example.com", Value: key}},    // the program never holds it
	MemoryMiB: 512,
	Timeout:   30 * time.Second,
}

result, err := box.Run(ctx, "python3", "/work/job.py") // to the end
fmt.Println(result.ExitCode, string(result.Stdout), result.Refusals)

process, err := box.Start(ctx, "sh") // or talk to it
io.WriteString(process.Stdin, "echo $((6 * 7))\n")
line, err := bufio.NewReader(process.Stdout).ReadString('\n')
process.Stdin.Close()
result, err = process.Wait()
```

The program ends when `ctx` is done.

## What it needs

It runs the `nautra` program, tested with 0.9.1: install it [as its documentation says](https://nautrahq.github.io/nautra/get-started/install/), or name it with `NAUTRA_BIN` or `Box.Binary`. Go 1.24 or newer.

- macOS on Apple silicon, or Linux on x86-64 or arm64.
- Linux images are the `linux/arm64` ones on every machine. A WebAssembly program is run with `Wasm: true`.

## What a grant opens

- **Volumes**: a directory, only to be read unless you say it is writable. A Linux program sees it as it was when the run began.
- **Network**: `host:port`. A name that leads to this machine, a private network or cloud metadata is refused. To reach such a host, give its address too: `"wiki.internal:80", "10.0.0.7:80"`. From a Linux image only HTTP and HTTPS leave, and only to names. In the box, `localhost` is the box.
- **Secrets**: a value put on HTTPS requests to one host. The program holds a placeholder.
- **Variables**: only what is given. They go to nautra by a private file, apart from values with a line break or with a space at either end, which are on its command line, where other users of the machine can see them.

`Result.Refusals` tells what the program tried and was not allowed to do, and `Result.Usage` what it used: processor time, and memory at its most.

`Box.MaxOutput` is how much of its output is held. Set it for a program you do not trust: one that never stops writing would fill your memory.

Nautra itself is given `HOME`, `PATH`, `TMPDIR` and `NAUTRA_*` of your process's variables, and no others.

An exit code other than 0 is not an error. A `*RefusedError` says that nautra did not start the program, and why.

## Development

`go test ./...` runs the tests, with the `nautra` on `PATH` or in `NAUTRA_BIN`.

The same box for other places: [nautra-ts](https://github.com/nautrahq/nautra-ts), [nautra-swift](https://github.com/nautrahq/nautra-swift) and [nautra-kotlin](https://github.com/nautrahq/nautra-kotlin) run inside an application, without the program; [nautra-python](https://github.com/nautrahq/nautra-python) and [nautra-ruby](https://github.com/nautrahq/nautra-ruby) run the program, as this does.

Licensed under Apache-2.0, see `LICENSE` and `NOTICE`.
