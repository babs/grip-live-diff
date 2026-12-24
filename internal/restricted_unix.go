//go:build unix

package internal

import (
	"os"
	"path/filepath"
	"syscall"
)

// isRestrictedMode reports an owner-only permission (no group or other bits, e.g. 0400, 0600, 0700).
func isRestrictedMode(mode os.FileMode) bool {
	return mode.Perm()&0o077 == 0
}

// physicalGetwd returns the kernel's physical working directory rather than lexical $PWD,
// matching how http.Dir resolves ".." under a symlinked cwd.
func physicalGetwd() (string, error) {
	if wd, err := syscall.Getwd(); err == nil {
		return wd, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if real, rerr := filepath.EvalSymlinks(wd); rerr == nil {
		return real, nil
	}
	return wd, nil
}

// physicalAbs resolves p against the physical working directory when p is relative,
// matching kernel traversal of ".." under a symlinked cwd.
func physicalAbs(p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	wd, err := physicalGetwd()
	if err != nil {
		return filepath.Abs(p)
	}
	return filepath.Join(wd, p), nil
}
