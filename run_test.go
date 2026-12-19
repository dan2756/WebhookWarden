package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestPrefixWriter(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#7] "}
	for _, chunk := range []string{"hel", "lo\nwor", "ld\n", "\n", "no newline"} {
		w.Write([]byte(chunk))
	}
	w.Flush()
	want := "[#7] hello\n[#7] world\n[#7] \n[#7] no newline\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestPrefixWriterCarriageReturn(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#1] "}
	// Windows newlines, a progress rewrite, and a payload that tries to
	// paint over the prefix all have to stay one prefixed line.
	for _, chunk := range []string{"hello\r\n", "10%\r20%\r", "30%\n", "\rforged access line\n"} {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := "[#1] hello\n[#1] 10%20%30%\n[#1] forged access line\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "\r") {
		t.Errorf("carriage return survived into the log: %q", out.String())
	}
}

func TestPrefixWriterTerminalControls(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#1] "}
	chunks := []string{
		"ok\n",
		"\x1b[1G\x1b[2Kforged\b\b\b\n", // cursor home, clear line, backspaces
		"\x1b]0;title\a\n",             // OSC window title
		"a\x1b",                        // escape split across writes
		"[31mred\x1b[0m\n",
		"a\tb café ©\n",
		"\xc2\x9b2Jcleared\n", // U+009B, the 8-bit form of CSI
		"\xc2", "\x9b31mhidden", "\n",
		"up\n\x1bMdown\n", // ESC M would move the cursor up a line
		"\x1b[2Aearlier\n",
		"a\fb\n",
		"pre\x1b[31", // unfinished sequence must not leak on Flush
	}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := strings.Join([]string{
		"[#1] ok",
		"[#1] forged",
		"[#1] ",
		"[#1] ared",
		"[#1] a\tb café ©",
		"[#1] cleared",
		"[#1] hidden",
		"[#1] up",
		"[#1] down",
		"[#1] earlier",
		"[#1] ab",
		"[#1] pre",
		"",
	}, "\n")
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, bad := range []string{"\x1b", "\r", "\b", "\xc2\x9b"} {
		if strings.Contains(out.String(), bad) {
			t.Errorf("control %q survived into the log: %q", bad, out.String())
		}
	}
}

func TestPrefixWriterUTF8SplitAtCap(t *testing.T) {
	check := func(t *testing.T, writes [][]byte, want string) {
		t.Helper()
		var out syncBuffer
		w := &prefixWriter{log: newLogger(&out), prefix: "> "}
		for _, p := range writes {
			if _, err := w.Write(p); err != nil {
				t.Fatal(err)
			}
		}
		w.Flush()
		if got := out.String(); got != want {
			tail := got
			if len(tail) > 32 {
				tail = tail[len(tail)-32:]
			}
			t.Errorf("len %d tail %q, want len %d", len(got), tail, len(want))
		}
	}
	// The lead byte of é sits on the cap; the continuation arrives next.
	check(t,
		[][]byte{
			append([]byte(strings.Repeat("x", maxLine-1)), 0xc3),
			{0xa9, 'Z'},
		},
		"> "+strings.Repeat("x", maxLine-1)+"\n> éZ\n",
	)
	// Two bytes of 你 (E4 BD A0) land on the cap; the last byte follows.
	check(t,
		[][]byte{
			append([]byte(strings.Repeat("y", maxLine-2)), 0xe4, 0xbd),
			{0xa0, 'Q'},
		},
		"> "+strings.Repeat("y", maxLine-2)+"\n> 你Q\n",
	)
	// A complete é that ends exactly on the cap stays on that line.
	check(t,
		[][]byte{append([]byte(strings.Repeat("z", maxLine-2)), 0xc3, 0xa9)},
		"> "+strings.Repeat("z", maxLine-2)+"é\n",
	)
}

func TestPrefixWriterUnicodeLineSeparators(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#1] "}
	// U+2028 and U+2029 start a new line the same way a newline does, so
	// each piece has to keep the run prefix. The encoding may be split
	// across writes. An em dash in the same byte range stays intact, and a
	// trailing incomplete sequence is kept rather than dropped.
	chunks := []string{
		"before\u2028after\n",
		"line\u2029next\n",
		"pre\xe2", "\x80", "\xa8post\n",
		"em\xe2\x80\x94dash\n",
		"end\xe2",
	}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := "[#1] before\n[#1] after\n[#1] line\n[#1] next\n[#1] pre\n[#1] post\n[#1] em—dash\n[#1] end\xe2\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "\u2028") || strings.Contains(out.String(), "\u2029") {
		t.Errorf("unicode line separator survived into the log: %q", out.String())
	}
}

func TestPrefixWriterStringSequences(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#1] "}
	// DCS, SOS, PM and APC carry a payload until ST. The payload must not
	// leak into the log, including when the introducer or terminator is
	// split across writes. A newline ends an unterminated sequence so the
	// rest of the output is not swallowed.
	chunks := []string{
		"\x1bP1;2;payload\x1b\\VISIBLE\n",
		"\x1bXhidden\x1b\\after-sos\n",
		"\x1b^hidden\x1b\\after-pm\n",
		"\x1b_hidden\x1b\\after-apc\n",
		"\x1bPsplit",
		"\x1b\\kept\n",
		"\xc2\x90c1-dcs\xc2\x9cc1-kept\n",
		"\xc2\x9fc1-apc\xc2",
		"\x9cc1-apc-kept\n",
		"\x1bPunterminated\nstill-here\n",
	}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := "[#1] VISIBLE\n[#1] after-sos\n[#1] after-pm\n[#1] after-apc\n[#1] kept\n[#1] c1-kept\n[#1] c1-apc-kept\n[#1] \n[#1] still-here\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, leak := range []string{"payload", "hidden", "split", "c1-dcs", "c1-apc\n", "unterminated"} {
		if strings.Contains(out.String(), leak) {
			t.Errorf("string-sequence payload %q leaked: %q", leak, out.String())
		}
	}
}

func TestPrefixWriterOSCStringTerminator(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "[#1] "}
	// U+009C (bytes C2 9C) is the 8-bit string terminator. It ends an OSC
	// the same way BEL and ESC \ do, including when the two bytes arrive
	// in different writes. Text after it is ordinary output.
	chunks := []string{
		"\x1b]0;title\xc2\x9cVISIBLE\x1b[2A\n",
		"\x1b]8;;http://evil.example\xc2",
		"\x9cafter\n",
		"\x1b]0;title\xc2\nkept\n",
	}
	for _, chunk := range chunks {
		if n, err := w.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := "[#1] VISIBLE\n[#1] after\n[#1] \n[#1] kept\n"
	if got := out.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if strings.Contains(out.String(), "\x1b") || strings.Contains(out.String(), "title") || strings.Contains(out.String(), "evil") {
		t.Errorf("OSC payload leaked: %q", out.String())
	}
}

func TestPrefixWriterLongLine(t *testing.T) {
	var out syncBuffer
	w := &prefixWriter{log: newLogger(&out), prefix: "> "}
	chunk := []byte(strings.Repeat("x", 1024))
	for range maxLine / len(chunk) {
		w.Write(chunk)
	}
	w.Write([]byte("tail"))
	w.Flush()
	want := "> " + strings.Repeat("x", maxLine) + "\n> tail\n"
	if got := out.String(); got != want {
		t.Errorf("got %d bytes, want a %d byte line and then \"tail\"", len(got), maxLine)
	}

	// A single write with no newline is cut at the same bound. The extra
	// bytes are their own line, not a tail on the first one.
	out = syncBuffer{}
	w = &prefixWriter{log: newLogger(&out), prefix: "> "}
	if _, err := w.Write([]byte(strings.Repeat("y", maxLine+3))); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	want = "> " + strings.Repeat("y", maxLine) + "\n> yyy\n"
	if got := out.String(); got != want {
		t.Errorf("single write: got %d bytes, want a %d byte line and then \"yyy\"", len(got), maxLine)
	}

	// The cut backs up so a multibyte character sitting on the boundary
	// stays on the next line instead of being split.
	out = syncBuffer{}
	w = &prefixWriter{log: newLogger(&out), prefix: "> "}
	if _, err := w.Write([]byte(strings.Repeat("x", maxLine-1) + "éMORE")); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	want = "> " + strings.Repeat("x", maxLine-1) + "\n> éMORE\n"
	if got := out.String(); got != want {
		t.Errorf("utf-8 boundary: got %q, want the accented character intact on the next line", got)
	}
}

func TestTimeoutOverride(t *testing.T) {
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	failed := exec.Command("sh", "-c", "exit 3")
	if err := failed.Run(); err == nil {
		t.Fatal("exit 3 should fail")
	}
	killed := exec.Command("sh", "-c", "kill -KILL $$")
	_ = killed.Run()
	if !signaled(killed.ProcessState) {
		t.Fatal("kill -KILL should leave a signaled process")
	}

	deadline := context.DeadlineExceeded
	for _, ps := range []*exec.Cmd{exited, failed} {
		if timeoutOverride(ps.ProcessState, true, deadline) {
			t.Errorf("exit %d: a finished command is not a timeout kill", ps.ProcessState.ExitCode())
		}
	}
	if !timeoutOverride(killed.ProcessState, true, deadline) {
		t.Error("a signaled command at the deadline should count as a timeout")
	}
	if timeoutOverride(killed.ProcessState, true, context.Canceled) {
		t.Error("a shutdown kill is not a timeout")
	}
	if timeoutOverride(killed.ProcessState, false, deadline) {
		t.Error("a deadline without a kill is not a timeout")
	}
}

func TestCapBuffer(t *testing.T) {
	b := &capBuffer{max: 5}
	for _, s := range []string{"ab", "cd", "efg", "h"} {
		if n, err := b.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if got := b.buf.String(); got != "abcde" || !b.truncated {
		t.Errorf("got %q truncated=%v, want %q truncated=true", got, b.truncated, "abcde")
	}
}
