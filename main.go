// Command hook is a small local webhook receiver that runs a command on
// every POST it receives.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const usage = `hook - run a command on every webhook POST

Usage:
  hook [flags] -- <program> [args...]   run program directly
  hook [flags] '<shell command>'        run a single string with sh -c

Each POST runs the command once, with the request body on stdin and the
request details in HOOK_* environment variables. Runs are queued and
executed one at a time, in order. GET or HEAD of / (or of --path) returns a
small JSON status document; other methods get 405.

Flags:
  -p, --port N          port to listen on (default 9000)
      --bind ADDR       address to bind, with no port (default 127.0.0.1;
                        0.0.0.0 exposes hook to the whole network; IPv6 may
                        be written [::1]; unmatched brackets are rejected;
                        set the port with --port)
      --path PATH       only serve PATH, a URL path with no query or fragment;
                        any other path is 404
      --secret S        require a valid HMAC-SHA256 signature (or set HOOK_SECRET)
      --sync            wait for the command and respond with its output
                        (200 on success, 500 on a non-zero exit)
      --concurrent      let runs overlap instead of queueing them
      --max-queue N     answer 503 while N runs are running or waiting
                        (default 100, 0 = no limit)
      --timeout D       kill a run that takes longer than D, e.g. 30s or 5m
                        (default 0, no limit)
      --max-body SIZE   answer 413 to bodies larger than SIZE (default 10MB,
                        0 = no limit)
      --shutdown-timeout D
                        on SIGINT/SIGTERM, wait this long for a running command
                        before killing it (default 30s)
  -q, --quiet           don't forward the command's output to stderr
  -h, --help            show this help
      --version         print the version and exit

Environment passed to the command:
  HOOK_METHOD, HOOK_PATH, HOOK_QUERY, HOOK_REMOTE_ADDR, HOOK_CONTENT_TYPE
  HOOK_HEADER_<NAME>    one per request header, e.g. HOOK_HEADER_X_GITHUB_EVENT

Examples:
  HOOK_SECRET=s3cret hook --path /deploy --timeout 10m -- ./deploy.sh
  hook --sync -p 8080 'git pull --ff-only && make'
`

type config struct {
	port        int
	bind        string
	path        string
	secret      string
	sync        bool
	concurrent  bool
	maxQueue    int
	timeout     time.Duration
	maxBody     int64
	shutdown    time.Duration
	quiet       bool
	argv        []string
	showVersion bool
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseArgs(args, os.Getenv)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(stdout, usage)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "hook: %v\nRun 'hook --help' for usage.\n", err)
		return 2
	case cfg.showVersion:
		fmt.Fprintln(stdout, "hook", version())
		return 0
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.bind, strconv.Itoa(cfg.port)))
	if err != nil {
		fmt.Fprintf(stderr, "hook: %v\n", err)
		return 1
	}
	log := newLogger(stderr)
	srv := newServer(cfg, log)
	log.Printf("listening on http://%s%s, running %q", ln.Addr(), cfg.path, cfg.argv)
	if cfg.secret == "" && !isLoopback(cfg.bind) {
		log.Printf("warning: listening on %s without --secret, anyone who can reach it can run the command", cfg.bind)
	}

	// Runs live in their own process groups, so a Ctrl-C in the terminal
	// reaches only hook. It stops taking requests, lets the running command
	// finish (up to --shutdown-timeout) and exits; a second signal kills the
	// command right away.
	sigc := make(chan os.Signal, 2)
	signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigc)

	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()

	select {
	case err := <-errc:
		log.Printf("%v", err)
		return 1
	case sig := <-sigc:
		log.Printf("received %s, shutting down", sig)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.shutdown)
	defer cancel()
	go func() {
		select {
		case <-sigc:
			log.Printf("received second signal, killing running commands")
			cancel()
		case <-ctx.Done():
		}
	}()
	if running, _ := srv.queue.stats(); running > 0 {
		log.Printf("waiting up to %s for %d running command(s)", cfg.shutdown, running)
	}
	if err := srv.shutdown(ctx, hs); err != nil {
		log.Printf("%v", err)
		return 1
	}
	return 0
}

func parseArgs(args []string, getenv func(string) string) (*config, error) {
	cfg := &config{}
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.IntVar(&cfg.port, "p", 9000, "")
	fs.IntVar(&cfg.port, "port", 9000, "")
	fs.StringVar(&cfg.bind, "bind", "127.0.0.1", "")
	fs.StringVar(&cfg.path, "path", "", "")
	fs.StringVar(&cfg.secret, "secret", getenv("HOOK_SECRET"), "")
	fs.BoolVar(&cfg.sync, "sync", false, "")
	fs.BoolVar(&cfg.concurrent, "concurrent", false, "")
	fs.IntVar(&cfg.maxQueue, "max-queue", 100, "")
	fs.DurationVar(&cfg.timeout, "timeout", 0, "")
	maxBody := byteSize(10 << 20)
	fs.Var(&maxBody, "max-body", "")
	fs.DurationVar(&cfg.shutdown, "shutdown-timeout", 30*time.Second, "")
	fs.BoolVar(&cfg.quiet, "q", false, "")
	fs.BoolVar(&cfg.quiet, "quiet", false, "")
	fs.BoolVar(&cfg.showVersion, "version", false, "")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	cfg.maxBody = int64(maxBody)
	if cfg.showVersion {
		return cfg, nil
	}
	if cfg.port < 0 || cfg.port > 65535 {
		return nil, fmt.Errorf("invalid port %d", cfg.port)
	}
	if cfg.maxQueue < 0 {
		return nil, fmt.Errorf("invalid --max-queue %d", cfg.maxQueue)
	}
	if cfg.timeout < 0 {
		return nil, fmt.Errorf("invalid --timeout %s", cfg.timeout)
	}
	if cfg.shutdown < 0 {
		return nil, fmt.Errorf("invalid --shutdown-timeout %s", cfg.shutdown)
	}
	bind, err := normalizeBind(cfg.bind)
	if err != nil {
		return nil, err
	}
	cfg.bind = bind
	if cfg.path != "" && !strings.HasPrefix(cfg.path, "/") {
		return nil, fmt.Errorf("--path must start with /, got %q", cfg.path)
	}
	if pathHasCTL(cfg.path) {
		return nil, fmt.Errorf("--path contains a control character: %q", cfg.path)
	}
	// Compared against URL.Path, which never includes a query or fragment,
	// so a flag that has one can never match a request.
	if strings.ContainsAny(cfg.path, "?#") {
		return nil, fmt.Errorf("--path must be a URL path without a query or fragment, got %q", cfg.path)
	}

	rest := fs.Args()
	if len(rest) == 0 {
		return nil, errors.New("no command given")
	}
	// A single argument without "--" is a shell command line, so that
	// `hook 'make deploy && say done'` does what it looks like. Anything
	// else is executed directly, without a shell.
	n := len(args) - len(rest)
	dashdash := n > 0 && args[n-1] == "--"
	if len(rest) == 1 && !dashdash {
		cfg.argv = []string{"sh", "-c", rest[0]}
	} else {
		cfg.argv = rest
	}
	return cfg, nil
}

// normalizeBind accepts the host from --bind. IPv6 addresses are often
// written with brackets, as in [::1], but net.JoinHostPort adds brackets
// itself, so a second pair would be listened on as [[::1]]:port and fail.
// An empty address would listen on every interface; reject it instead of
// guessing that was intended. Surrounding space is trimmed first, so a
// blank value is empty too. A host:port value is rejected too: the port
// is a separate flag, and leaving it in would make the listen address
// something like 127.0.0.1:9000:9000.
func normalizeBind(host string) (string, error) {
	orig := host
	// Space around the address is easy to pick up from a config file or
	// a copied flag. It is not part of the host: listen would look up
	// "127.0.0.1 " as a name, and "[::1] " would miss the bracket strip.
	host = strings.TrimSpace(host)
	if _, _, err := net.SplitHostPort(host); err == nil {
		return "", fmt.Errorf("--bind %q includes a port; set it with --port", orig)
	}
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "", fmt.Errorf("invalid --bind %q", orig)
	}
	// One pair of brackets is the documented IPv6 form. Anything left
	// over, as in [[::1]] or [::1, would be passed to listen and fail
	// with an address error that does not mention --bind.
	if strings.ContainsAny(host, "[]") {
		return "", fmt.Errorf("invalid --bind %q", orig)
	}
	return host, nil
}

func isLoopback(host string) bool {
	// Host names are case-insensitive. --bind LocalHost listens on
	// 127.0.0.1, the same as localhost, and must not warn as if it
	// were exposed.
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}
