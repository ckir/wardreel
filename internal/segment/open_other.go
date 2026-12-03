//go:build !windows

package segment

import "os"

// OpenForRead opens path for reading. Non-Windows platforms support unlinking
// open files by default.
func OpenForRead(path string) (*os.File, error) {
	return os.Open(path)
}
