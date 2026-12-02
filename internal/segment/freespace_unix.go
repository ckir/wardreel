//go:build unix

package segment

import "golang.org/x/sys/unix"

// DiskFree reports the bytes available to this user in the folder's file
// system.
func DiskFree(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
