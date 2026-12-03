//go:build !windows
// +build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
)

// rootOnlyPath reports whether path, after its symlinks, and every directory
// above it belong to root and cannot be written by anyone else. The agent
// runs as root: a tool run from a directory its user can write (Homebrew's,
// which belongs to the Mac's user) would let that user run anything as root.
func rootOnlyPath(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for p := real; ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			return false
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || fi.Mode().Perm()&0o022 != 0 {
			return false
		}
		if parent := filepath.Dir(p); parent == p {
			return true
		}
	}
}
