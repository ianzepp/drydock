//go:build unix

package gitstore

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameReserved replaces the empty destination reservation made by
// publishFallback. unix.Renameat is used instead of os.Rename because
// os.Rename refuses to replace an existing directory, even an empty one.
func renameReserved(old, new string) error {
	if err := unix.Renameat(unix.AT_FDCWD, old, unix.AT_FDCWD, new); err != nil {
		return &os.LinkError{Op: "rename", Old: old, New: new, Err: err}
	}
	return nil
}
