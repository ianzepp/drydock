//go:build !unix

package gitstore

import (
	"errors"
	"os"
)

// renameReserved fails rather than publish without an atomic no-replace
// primitive, so a concurrently created destination is never replaced.
func renameReserved(old, new string) error {
	return &os.LinkError{Op: "rename", Old: old, New: new, Err: errors.ErrUnsupported}
}
