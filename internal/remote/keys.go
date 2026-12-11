package remote

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"

	"golang.org/x/term"
)

// ErrCancelled is returned when the user pressed Ctrl+C during key setup.
var ErrCancelled = errors.New("login cancelled")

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
	orig := c.Host
	if err := c.setupKey(bufio.NewReader(os.Stdin)); err != nil {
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
func (c *Client) setupKey(in *bufio.Reader) error {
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
		line, err := readLine(in, sig)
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
		cp := exec.Command("ssh-copy-id", "-i", key+".pub", "-o", "ConnectTimeout=10", c.Host)
		cp.Stdin, cp.Stdout, cp.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cp.Run(); err != nil {
			if len(sig) > 0 {
				fmt.Fprintln(os.Stderr)
				return ErrCancelled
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

// readLine reads one line, or returns ErrCancelled on Ctrl+C.
// shortcut: on Ctrl+C the reading goroutine stays blocked on stdin until the
// next line; fine because the command then ends.
func readLine(in *bufio.Reader, sig <-chan os.Signal) (string, error) {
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
