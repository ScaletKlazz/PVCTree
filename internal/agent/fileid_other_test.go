//go:build !linux

package agent

import "os"

func fileID(os.FileInfo) uint64 { return 0 } // no inode numbers to compare here
