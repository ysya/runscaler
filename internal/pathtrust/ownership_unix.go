//go:build !windows

package pathtrust

import (
	"io/fs"
	"syscall"
)

func OwnershipOf(info fs.FileInfo) (Ownership, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Ownership{}, false
	}
	return Ownership{UID: st.Uid, GID: st.Gid, Links: uint64(st.Nlink)}, true
}
