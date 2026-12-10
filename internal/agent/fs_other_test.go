//go:build !linux

package agent

import "testing"

func TestMountIDIgnoredOffLinux(t *testing.T) { // behaviour on other OSes is unchanged: no statx, no openat2
	l, v := LocalFS{}, newVol(t, "u")
	v.MountID = 42
	put(t, v, "a.txt", "x")
	if _, err := l.Stat(v, "/a.txt"); err != nil {
		t.Fatalf("a non-zero MountID must be ignored here: %v", err)
	}
}
