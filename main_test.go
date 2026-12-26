package main

import (
	"errors"
	"flag"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestRunExitCodes(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := run([]string{"-h"}, &stdout, &stderr); code != 0 {
		t.Errorf("--help: exit %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "Usage:") {
		t.Errorf("--help stdout = %q, want usage", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("--help stderr = %q, want empty", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--version"}, &stdout, &stderr); code != 0 {
		t.Errorf("--version: exit %d, want 0", code)
	}
	if !strings.HasPrefix(stdout.String(), "hook ") {
		t.Errorf("--version stdout = %q, want hook <version>", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(nil, &stdout, &stderr); code != 2 {
		t.Errorf("no command: exit %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "no command given") {
		t.Errorf("no command stderr = %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--nope", "true"}, &stdout, &stderr); code != 2 {
		t.Errorf("bad flag: exit %d, want 2", code)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-p", strconv.Itoa(port), "true"}, &stdout, &stderr); code != 1 {
		t.Errorf("listen on a taken port: exit %d, want 1 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "hook:") {
		t.Errorf("listen failure stderr = %q, want a hook: error", stderr.String())
	}
}

func noenv(string) string { return "" }

func TestParseArgsCommand(t *testing.T) {
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"make deploy && say done"}, []string{"sh", "-c", "make deploy && say done"}},
		{[]string{"-p", "9001", "make deploy"}, []string{"sh", "-c", "make deploy"}},
		{[]string{"--", "./deploy.sh", "arg"}, []string{"./deploy.sh", "arg"}},
		{[]string{"-p", "9001", "--", "./deploy.sh"}, []string{"./deploy.sh"}},
		{[]string{"./deploy.sh", "-x"}, []string{"./deploy.sh", "-x"}},
	}
	for _, tt := range tests {
		cfg, err := parseArgs(tt.args, noenv)
		if err != nil {
			t.Errorf("parseArgs(%q): %v", tt.args, err)
			continue
		}
		if !slices.Equal(cfg.argv, tt.want) {
			t.Errorf("parseArgs(%q) argv = %q, want %q", tt.args, cfg.argv, tt.want)
		}
	}
}

func TestParseArgsFlags(t *testing.T) {
	cfg, err := parseArgs([]string{"--port", "8080", "--bind", "0.0.0.0", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 8080 || cfg.bind != "0.0.0.0" {
		t.Errorf("got port %d bind %q", cfg.port, cfg.bind)
	}

	cfg, err = parseArgs([]string{"true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.port != 9000 || cfg.bind != "127.0.0.1" {
		t.Errorf("defaults: got port %d bind %q", cfg.port, cfg.bind)
	}

	cfg, err = parseArgs([]string{"--path", "/deploy", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.path != "/deploy" {
		t.Errorf("path = %q, want /deploy", cfg.path)
	}
}

func TestParseArgsBind(t *testing.T) {
	cfg, err := parseArgs([]string{"--bind", "LocalHost", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.bind != "LocalHost" || !isLoopback(cfg.bind) {
		t.Errorf("bind = %q, loopback %v; want LocalHost and loopback", cfg.bind, isLoopback(cfg.bind))
	}

	cfg, err = parseArgs([]string{"--bind", "[::1]", "--port", "0", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.bind != "::1" || !isLoopback(cfg.bind) {
		t.Fatalf("bind = %q, loopback %v; want ::1 and loopback", cfg.bind, isLoopback(cfg.bind))
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.bind, strconv.Itoa(cfg.port)))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()

	cfg, err = parseArgs([]string{"--bind", "[127.0.0.1]", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.bind != "127.0.0.1" || !isLoopback(cfg.bind) {
		t.Errorf("bind = %q, loopback %v", cfg.bind, isLoopback(cfg.bind))
	}

	cfg, err = parseArgs([]string{"--bind", "[::]", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.bind != "::" || isLoopback(cfg.bind) {
		t.Errorf("bind = %q, loopback %v; want :: and not loopback", cfg.bind, isLoopback(cfg.bind))
	}

	// Surrounding space is not part of the address. Leaving it in makes
	// listen look up a hostname with a space, or reject "[::1] " as leftover
	// brackets, instead of binding the address the user meant.
	for _, host := range []string{" 127.0.0.1", "127.0.0.1 ", " [::1] ", "\tlocalhost\n"} {
		cfg, err = parseArgs([]string{"--bind", host, "true"}, noenv)
		if err != nil {
			t.Errorf("--bind %q: %v", host, err)
			continue
		}
		want := strings.TrimSpace(host)
		if want == "[::1]" {
			want = "::1"
		}
		if cfg.bind != want || !isLoopback(cfg.bind) {
			t.Errorf("--bind %q: bind = %q loopback %v, want %q and loopback", host, cfg.bind, isLoopback(cfg.bind), want)
		}
	}

	for _, host := range []string{"127.0.0.1:9000", "[::1]:9000", "localhost:80", ":80"} {
		_, err = parseArgs([]string{"--bind", host, "true"}, noenv)
		if err == nil || !strings.Contains(err.Error(), "--port") {
			t.Errorf("--bind %s: got %v, want an error telling the user to use --port", host, err)
		}
	}

	for _, host := range []string{"127.0.0.1", "localhost", "LocalHost", "LOCALHOST", "::1", "::ffff:127.0.0.1"} {
		if !isLoopback(host) {
			t.Errorf("%s should be loopback", host)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.0.2.1", "[::1]"} {
		if isLoopback(host) {
			t.Errorf("%s should not be loopback before brackets are stripped", host)
		}
	}
}

func TestParseArgsMaxBody(t *testing.T) {
	cfg, err := parseArgs([]string{"--max-body", "0", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.maxBody != 0 {
		t.Errorf("maxBody = %d, want 0 (no limit)", cfg.maxBody)
	}

	cfg, err = parseArgs([]string{"--max-body", "1.5MB", "true"}, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.maxBody != 3<<19 {
		t.Errorf("maxBody = %d, want %d", cfg.maxBody, 3<<19)
	}
}

func TestParseArgsSecret(t *testing.T) {
	env := func(k string) string {
		if k == "HOOK_SECRET" {
			return "from-env"
		}
		return ""
	}
	cfg, err := parseArgs([]string{"true"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.secret != "from-env" {
		t.Errorf("secret = %q, want HOOK_SECRET value", cfg.secret)
	}
	cfg, err = parseArgs([]string{"--secret", "from-flag", "true"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.secret != "from-flag" {
		t.Errorf("secret = %q, want --secret to win over HOOK_SECRET", cfg.secret)
	}
}

func TestParseArgsErrors(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"-p", "9000"},
		{"--"},
		{"-p", "70000", "true"},
		{"--nope", "true"},
		{"--path", "deploy", "true"},
		{"--max-queue", "-1", "true"},
		{"--max-body", "0.5", "true"},
		{"--max-body", "0.9B", "true"},
		{"--path", "/deploy\n", "true"},
		{"--path", "/deploy\x00", "true"},
		{"--path", "/deploy\u0085", "true"},
		{"--path", "/deploy\u2028", "true"},
		{"--path", "/deploy\u2029", "true"},
		{"--path", "/deploy?x=1", "true"},
		{"--path", "/deploy#frag", "true"},
		{"--bind", "", "true"},
		{"--bind", "   ", "true"},
		{"--bind", "[]", "true"},
		{"--bind", "[[::1]]", "true"},
		{"--bind", "[::1", "true"},
		{"--bind", "::1]", "true"},
		{"--bind", "127.0.0.1:9000", "true"},
		{"--bind", "[::1]:9000", "true"},
	} {
		if _, err := parseArgs(args, noenv); err == nil {
			t.Errorf("parseArgs(%q) succeeded, want error", args)
		}
	}
	if _, err := parseArgs([]string{"-h"}, noenv); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("-h: got %v, want flag.ErrHelp", err)
	}
}
