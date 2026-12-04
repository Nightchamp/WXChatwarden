//go:build unix

package cw

import (
	"errors"
	"os"
	"syscall"
)

// chownLike gives path the owner and group of info, tolerating a refusal
// when they already match (core._write_groups_file_atomic).
func chownLike(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	err := os.Chown(path, int(st.Uid), int(st.Gid))
	if err == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	cur, serr := os.Stat(path)
	if serr != nil {
		return err
	}
	if cst, ok := cur.Sys().(*syscall.Stat_t); ok && cst.Uid == st.Uid && cst.Gid == st.Gid {
		return nil
	}
	return err
}
