//go:build linux

package agent

import (
	"os"
	"syscall"
)

func fileID(fi os.FileInfo) uint64 { return fi.Sys().(*syscall.Stat_t).Ino }
