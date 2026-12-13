//go:build unix

package relay

import "syscall"

// diskFree reports the bytes an unprivileged process can still write on
// the filesystem holding dir; ok is false when that can't be read.
func diskFree(dir string) (free uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true
}
