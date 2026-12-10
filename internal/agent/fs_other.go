//go:build !linux

package agent

// Off Linux there is no statx mount ID and no openat2: os.Root alone confines paths and the existing check-then-rename is used.

func guard(Volume, ...resolve) error { return nil }

func renameNoReplace(Volume, string, string) (bool, error) { return false, nil }

// OwnMountID is always 0 (unknown) here.
func OwnMountID(string) uint64 { return 0 }
