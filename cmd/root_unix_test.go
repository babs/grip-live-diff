//go:build unix

package cmd

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A signal still ends the server with 128+n, the code a shell gives a process it killed.
func TestSignalExitCode(t *testing.T) {
	t.Parallel()

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()

			home := t.TempDir()
			docs := t.TempDir() + "/docs"
			if err := os.MkdirAll(docs, 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestPendingHelper$") //nolint:gosec // the test binary itself
			cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CACHE_HOME="+home, "XDG_CONFIG_HOME="+home,
				"GLD_TEST_PENDING_ARGS="+strings.Join([]string{"-b=false", "-p", "0", docs}, "\n"))
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			started := make(chan struct{})
			go func() {
				sc := bufio.NewScanner(stdout)
				for sc.Scan() {
					if strings.Contains(sc.Text(), "Starting server") {
						close(started)
						break
					}
				}
				for sc.Scan() { //nolint:revive // drain, so the child never blocks on its output
				}
			}()
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("no start line within 10 s")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 128+int(sig) {
				t.Fatalf("expected exit %d, got %v", 128+int(sig), err)
			}
		})
	}
}

// 014-AC7, 014-AC8, 014-AC10: CLI refuses a 0600 file by default and serves it with --restricted-files.
func TestRestrictedFilesFlagCLI(t *testing.T) {
	t.Parallel()

	docs := t.TempDir() + "/docs"
	if err := os.MkdirAll(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := docs + "/secret.md"
	if err := os.WriteFile(secret, []byte("# secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secret, 0o600); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	env := append(os.Environ(), "HOME="+home, "XDG_CACHE_HOME="+home, "XDG_CONFIG_HOME="+home)

	// Without --restricted-files: exits non-zero mentioning --restricted-files.
	deny := exec.Command(os.Args[0], "-test.run=^TestPendingHelper$") //nolint:gosec // the test binary itself
	deny.Env = append(env, "GLD_TEST_PENDING_ARGS="+strings.Join([]string{"-b=false", "-p", "0", secret}, "\n"))
	out, err := deny.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit without --restricted-files, got output %q", out)
	}
	if !strings.Contains(string(out), "--restricted-files") {
		t.Fatalf("expected --restricted-files in error output, got %q", out)
	}

	// With --restricted-files: starts and stops cleanly on SIGINT.
	allow := exec.Command(os.Args[0], "-test.run=^TestPendingHelper$") //nolint:gosec // the test binary itself
	allow.Env = append(env, "GLD_TEST_PENDING_ARGS="+strings.Join([]string{"-b=false", "-p", "0", "--restricted-files", secret}, "\n"))
	stdout, err := allow.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := allow.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = allow.Process.Kill() })
	started := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "Starting server") {
				close(started)
				break
			}
		}
		for sc.Scan() { //nolint:revive // drain so child never blocks
		}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("no start line within 10 s with --restricted-files")
	}
	if err := allow.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = allow.Wait()
}
