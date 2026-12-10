package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
)

// Chmod changes permissions and/or ownership of the given paths (design §5). mode is limited to 0..7777 without setuid:
// setuid would let a user turn a file they can write into something they can execute as its owner. Symlinks are neither
// followed nor re-moded; their owner is changed with lchown, which affects the link itself. With recursive, directories are
// walked (symlinks not followed) and every entry is changed, reporting progress; a per-entry EPERM (NFS root_squash) is
// recorded in the result and does not stop the walk.
func (l LocalFS) Chmod(ctx context.Context, v Volume, paths []string, spec *ChmodSpec, emit func(Progress) error) (ChmodResult, error) {
	var res ChmodResult
	if v.ReadOnly {
		return res, ErrReadOnly
	}
	if spec == nil || (spec.Mode == nil && spec.UID == nil && spec.GID == nil) {
		return res, fmt.Errorf("%w: nothing to change", ErrInvalidMode)
	}
	if spec.Mode != nil && (*spec.Mode > 0o7777 || *spec.Mode&0o4000 != 0) {
		return res, fmt.Errorf("%w: %#o (setuid is not allowed)", ErrInvalidMode, *spec.Mode)
	}
	root, err := os.OpenRoot(v.Path)
	if err != nil {
		return res, err
	}
	defer root.Close()
	c := &chmod{ctx: ctx, root: root, v: v, spec: spec, emit: emit, res: &res}
	for _, p := range paths {
		rel, err := relPath(p)
		if err != nil {
			return res, err
		}
		if rel == "." || reserved(rel) {
			return res, ErrInvalidPath
		}
		if err := guard(v, resolve{rel, true}); err != nil {
			return res, err
		}
		if err := c.apply(rel); err != nil {
			return res, err
		}
	}
	return res, nil
}

type chmod struct {
	ctx  context.Context
	root *os.Root
	v    Volume
	spec *ChmodSpec
	emit func(Progress) error
	res  *ChmodResult
}

func (c *chmod) apply(rel string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	fi, err := c.root.Lstat(rel)
	if err != nil {
		return mapErr(err)
	}
	walk := c.spec.Recursive && fi.IsDir()
	// Leave directories traversable until their children are done. A locked directory
	// whose owner is being granted read and search access must instead be unlocked first.
	unlockFirst := walk && c.spec.UID == nil && c.spec.GID == nil && c.spec.Mode != nil &&
		fi.Mode().Perm()&0o500 != 0o500 && *c.spec.Mode&0o500 == 0o500
	if walk && !unlockFirst {
		if err := c.children(rel); err != nil {
			return err
		}
		if err := c.ctx.Err(); err != nil {
			return err
		}
		// The path may have been replaced by a symlink while walking the children.
		fi, err = c.root.Lstat(rel)
		if err != nil {
			return mapErr(err)
		}
	}
	// lchown first: changing the owner clears set-user-ID/set-group-ID bits, so the mode is applied afterwards.
	if c.spec.UID != nil || c.spec.GID != nil {
		uid, gid := -1, -1
		if c.spec.UID != nil {
			uid = *c.spec.UID
		}
		if c.spec.GID != nil {
			gid = *c.spec.GID
		}
		if err := c.root.Lchown(rel, uid, gid); err != nil {
			if c.entryFailed(rel, err) {
				return nil
			}
			return mapErr(err)
		}
	}
	isLink := fi.Mode()&fs.ModeSymlink != 0
	if c.spec.Mode != nil && !isLink { // a symlink's mode is meaningless: never touch the target through it
		if err := c.root.Chmod(rel, fs.FileMode(*c.spec.Mode)); err != nil {
			if c.entryFailed(rel, err) {
				return nil
			}
			return mapErr(err)
		}
	}
	c.res.Files++
	if c.emit != nil {
		if err := c.emit(Progress{Path: "/" + rel, FileDone: true, Files: c.res.Files}); err != nil {
			return err
		}
	}
	if unlockFirst {
		return c.children(rel)
	}
	return nil
}

func (c *chmod) children(rel string) error {
	d, err := c.root.Open(rel)
	if err != nil {
		return mapErr(err)
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return mapErr(err)
	}
	slices.SortFunc(ents, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, e := range ents {
		if err := c.apply(path.Join(rel, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// entryFailed records a permission failure for one entry and reports whether the change may go on (yes).
func (c *chmod) entryFailed(rel string, err error) bool {
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, os.ErrPermission) {
		return false
	}
	c.res.Failed = append(c.res.Failed, Failed{Path: "/" + rel, Code: "permission_denied", Err: ErrPermission})
	if c.emit != nil {
		_ = c.emit(Progress{Path: "/" + rel, Files: c.res.Files, Err: ErrPermission})
	}
	return true
}
