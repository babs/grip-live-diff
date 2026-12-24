//go:build windows

package internal

import (
	"os"
	"path/filepath"
)

// isRestrictedMode is a no-op on Windows where FileMode.Perm is synthesized (0666/0444).
func isRestrictedMode(os.FileMode) bool {
	return false
}

func physicalGetwd() (string, error) {
	return os.Getwd()
}

// physicalAbs delegates to filepath.Abs (syscall.FullPath) so Windows drive-root (\docs)
// and drive-relative (C:docs) paths resolve identically to os.Stat and http.Dir.
func physicalAbs(p string) (string, error) {
	return filepath.Abs(p)
}
