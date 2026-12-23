package remote

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"
)

// ErrCancelled is returned when the user pressed Ctrl+C during key setup.
var ErrCancelled = errors.New("login cancelled")

// ErrNoHome is returned when the password was accepted but the cluster has
// no home directory for the user, so no key can be stored there.
var ErrNoHome = errors.New("no home directory on the cluster")

// openKeyMaster opens the shared connection with key login only (no
// prompts) and returns what ssh printed on failure.
func (c *Client) openKeyMaster() (string, error) {
	// A file, not a pipe: the background master of `ssh -f` keeps stderr open,
	// and Run would wait on a pipe until the master exits.
	f, err := os.CreateTemp("", "cluster-ssh-*.log")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	cmd := exec.Command(c.SSH, c.sshArgs([]string{"-o", "ControlMaster=yes", "-o", "BatchMode=yes", "-f", "-N"}, "")...)
	cmd.Stderr = f
	err = cmd.Run()
	out, _ := os.ReadFile(f.Name())
	return strings.TrimSpace(string(out)), err
}

// keyRefused: the server would take a key but none of ours is installed.
func keyRefused(msg string) bool {
	return strings.Contains(msg, "Permission denied") && strings.Contains(msg, "publickey")
}

func unreachable(msg string) bool {
	for _, s := range []string{"Could not resolve hostname", "timed out", "Connection refused", "No route to host", "Network is unreachable"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// ChangeUser asks for the username (Enter keeps the current one) and logs in
// as that user, installing the key first if needed (setupKey). On success
// HostChanged saves the new user@host.
func (c *Client) ChangeUser() error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("changing the username needs a terminal to ask in")
	}
	in, stop, done := terminalInput()
	defer done()
	if in == nil {
		return fmt.Errorf("changing the username needs a terminal to ask in")
	}
	orig := c.Host
	if err := c.setupKey(in, stop); err != nil {
		c.Host = orig
		return err
	}
	c.hostSettled(orig)
	return nil
}

// setupKey asks for the username, then installs ~/.ssh/id_ed25519.pub with
// ssh-copy-id (which asks for the password once), repeating until the key is
// installed. A user whose key already works needs no password. A wrong
// username or password asks again; Ctrl+C quits. It
// leaves c.Host at the username tried last.
func (c *Client) setupKey(in *bufio.Reader, stop func()) error {
	// Some callers trap Ctrl+C (e.g. Reconnect), so watch for it here.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	defer signal.Stop(sig)
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	key := filepath.Join(home, ".ssh", "id_ed25519")
	if _, err := os.Stat(key + ".pub"); err != nil {
		fmt.Fprintf(os.Stderr, "Creating an SSH key at %s.\n", key)
		if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
			return err
		}
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
			return fmt.Errorf("ssh-keygen: %v: %s", err, out)
		}
	}
	_, hostname, ok := strings.Cut(c.Host, "@")
	if !ok {
		hostname = c.Host
	}
	for {
		user := c.sshUser()
		fmt.Fprintf(os.Stderr, "Username on %s [%s]: ", hostname, user)
		line, err := readLine(in, stop, sig)
		if err != nil {
			return err
		}
		if u := strings.TrimSpace(line); u != "" {
			user = u
		}
		c.Host = user + "@" + hostname
		if c.MasterAlive() {
			return nil
		}
		if _, err := c.openKeyMaster(); err == nil {
			return nil // key already installed for this user: no password needed
		}
		fmt.Fprintf(os.Stderr, "Enter the password for %s once; your key is installed so later logins need none.\n", c.Host)
		// ControlPath=none: no lingering ssh keeps the stderr pipe open.
		cp := exec.Command("ssh-copy-id", "-i", key+".pub", "-o", "ConnectTimeout=10", "-o", "ControlPath=none", c.Host)
		var errOut bytes.Buffer // ssh asks for the password on /dev/tty, so stderr can be read too
		cp.Stdin, cp.Stdout, cp.Stderr = os.Stdin, os.Stdout, io.MultiWriter(os.Stderr, &errOut)
		if err := cp.Run(); err != nil {
			if len(sig) > 0 || ExitCode(err) == 130 { // 130: ended by Ctrl+C, even if our signal is late
				fmt.Fprintln(os.Stderr)
				return ErrCancelled
			}
			if msg := errOut.String(); unreachable(msg) || dropped(msg) {
				return fmt.Errorf("%w: %s dropped the connection, as servers do after several failed logins in a row. Wait a few minutes and try again", ErrConnection, hostname)
			}
			if strings.Contains(errOut.String(), "Could not chdir to home directory") {
				return fmt.Errorf("%w: the password was accepted, but %s has no home directory for %s, so the key can't be stored. Ask the cluster's admins to restore it; trying again won't help", ErrNoHome, hostname, user)
			}
			fmt.Fprintln(os.Stderr, "Could not install the key (wrong username or password?). Try again, or Ctrl-C to quit.")
			continue
		}
		if msg, err := c.openKeyMaster(); err != nil {
			return fmt.Errorf("the key was installed but %s still refuses it: %s", hostname, msg)
		}
		return nil
	}
}

// dropped: the server closed the connection before asking for a password.
func dropped(msg string) bool {
	return strings.Contains(msg, "kex_exchange_identification") || strings.Contains(msg, "Connection reset") ||
		strings.Contains(msg, "Connection closed by")
}

// terminalInput opens the terminal for prompts through a handle of its own,
// so a read cut short by Ctrl+C is ended by closing it (stop). A read left
// pending on stdin would take keys from whatever runs next, such as the
// dashboard after a cancelled login. in is nil without a terminal; call done
// when finished.
func terminalInput() (in *bufio.Reader, stop, done func()) {
	nop := func() {}
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil, nop, nop
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return nil, nop, nop
	}
	closeTTY := func() { tty.Close() }
	return bufio.NewReader(tty), closeTTY, closeTTY
}

// readLine reads one line, or returns ErrCancelled on Ctrl+C. On Ctrl+C it
// calls stop (if any) to end the pending read, and waits briefly for it.
func readLine(in *bufio.Reader, stop func(), sig <-chan os.Signal) (string, error) {
	type result struct {
		line string
		err  error
	}
	got := make(chan result, 1)
	go func() { l, err := in.ReadString('\n'); got <- result{l, err} }()
	select {
	case r := <-got:
		if r.err != nil && (r.err != io.EOF || r.line == "") {
			return "", fmt.Errorf("no username given")
		}
		return r.line, nil
	case <-sig:
		fmt.Fprintln(os.Stderr)
		if stop != nil {
			stop()
			select { // the read ends once its file is closed
			case <-got:
			case <-time.After(time.Second):
			}
		}
		return "", ErrCancelled
	}
}

// sshUser is the username ssh would log in with, after ~/.ssh/config.
func (c *Client) sshUser() string {
	out, _ := exec.Command(c.SSH, "-G", c.Host).Output()
	for _, line := range strings.Split(string(out), "\n") {
		if u, ok := strings.CutPrefix(line, "user "); ok {
			return strings.TrimSpace(u)
		}
	}
	return os.Getenv("USER")
}
