//go:build linux

package main

import "syscall"

// mountReadOnly reports whether the volume is mounted read-only (ROX claims are mounted ro by the pod spec).
func mountReadOnly(p string) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(p, &st) == nil && st.Flags&1 != 0 // ST_RDONLY
}
