package remote

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTools puts stub ssh and ssh-copy-id on PATH. Key login works only for
// user "good", and only once ssh-copy-id has run for good@.
func fakeTools(t *testing.T) (dir string, c *Client) {
	dir = t.TempDir()
	t.Setenv("HOME", dir)
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nD="+dir+"\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("ssh", `echo "$*" >> $D/calls
case "$*" in
  *-G*) echo "user wrong"; echo "hostname h" ;;
  *"-O check"*) exit 255 ;;
  *BatchMode*) [ -n "$NET" ] && { echo "ssh: Could not resolve hostname h: Name or service not known" >&2; exit 255; }
     case "$*" in *good@h*) [ -f $D/installed ] && exit 0 ;; esac
     echo "x@h: Permission denied (publickey,password)." >&2; exit 255 ;;
  *-N*) exit 255 ;; # password login fails too
esac`)
	stub("ssh-copy-id", `echo "copy-id $*" >> $D/calls
[ -n "$DROP" ] && { echo "kex_exchange_identification: read: Connection reset by peer" >&2; exit 1; }
[ -n "$NOHOME" ] && { echo "Could not chdir to home directory /home/x: No such file or directory" >&2; exit 1; }
case "$*" in *good@h*) touch $D/installed ;; *) exit 1 ;; esac`)
	stub("ssh-keygen", `touch "$7" "$7.pub"`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	c = New("h")
	c.SSH = filepath.Join(dir, "ssh")
	c.ControlPath = filepath.Join(dir, "cm")
	return dir, c
}

func TestWrongUserAskedAgainThenSaved(t *testing.T) {
	_, c := fakeTools(t)
	var saved []string
	c.HostChanged = func(h string) { saved = append(saved, h) }
	if err := c.ensureMaster(bufio.NewReader(strings.NewReader("bad\ngood\n")), nil); err != nil {
		t.Fatal(err)
	}
	if c.Host != "good@h" || len(saved) != 1 || saved[0] != "good@h" {
		t.Errorf("host %q, saved %v; want good@h saved once", c.Host, saved)
	}
}

func TestFailedLoginKeepsOriginalHost(t *testing.T) {
	_, c := fakeTools(t)
	var saved []string
	c.HostChanged = func(h string) { saved = append(saved, h) }
	if err := c.ensureMaster(bufio.NewReader(strings.NewReader("bad\n")), nil); err == nil {
		t.Fatal("want an error: no right username and the password login fails")
	}
	if c.Host != "h" || len(saved) != 0 {
		t.Errorf("host %q, saved %v; want h and nothing saved", c.Host, saved)
	}
}

func TestEnsureMasterUnreachableAsksNothing(t *testing.T) {
	dir, c := fakeTools(t)
	t.Setenv("NET", "down")
	err := c.ensureMaster(bufio.NewReader(strings.NewReader("good\n")), nil)
	if err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Fatalf("got %v, want a could-not-reach error", err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if n := strings.Count(string(calls), "BatchMode"); n != 1 {
		t.Errorf("%d login attempts, want 1 (no password fallback when unreachable)", n)
	}
}

func TestKnownUserNeedsNoPassword(t *testing.T) {
	dir, c := fakeTools(t)
	os.WriteFile(filepath.Join(dir, "installed"), nil, 0o644) // key already on the cluster
	if err := c.setupKey(bufio.NewReader(strings.NewReader("good\n")), nil); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if c.Host != "good@h" || strings.Contains(string(calls), "copy-id") {
		t.Errorf("host %q, calls:\n%s\nwant good@h without ssh-copy-id", c.Host, calls)
	}
}

func TestMissingHomeStopsWithoutAskingAgain(t *testing.T) {
	_, c := fakeTools(t)
	t.Setenv("NOHOME", "1")
	err := c.ensureMaster(bufio.NewReader(strings.NewReader("good\nother\n")), nil)
	if !errors.Is(err, ErrNoHome) {
		t.Fatalf("got %v, want ErrNoHome", err)
	}
	if c.Host != "h" {
		t.Errorf("host %q, want the original h", c.Host)
	}
}

func TestDroppedConnectionStopsWithoutAskingAgain(t *testing.T) {
	_, c := fakeTools(t)
	t.Setenv("DROP", "1")
	err := c.ensureMaster(bufio.NewReader(strings.NewReader("good\nother\n")), nil)
	if !errors.Is(err, ErrConnection) || c.Host != "h" {
		t.Fatalf("got %v, host %q; want ErrConnection and host h", err, c.Host)
	}
}

// A cancelled prompt must end its read, or it takes keys from what runs next.
func TestCancelledReadEnds(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	sig := make(chan os.Signal, 1)
	sig <- os.Interrupt
	start := time.Now()
	if _, err := readLine(bufio.NewReader(r), func() { r.Close() }, sig); !errors.Is(err, ErrCancelled) {
		t.Fatalf("got %v, want ErrCancelled", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("took %v: the read did not end when its file was closed", d)
	}
}
