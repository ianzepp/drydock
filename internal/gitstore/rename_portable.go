package gitstore

import (
	"errors"
	"os"
)

// renameNoReplaceFallback fails safely when atomic exclusive rename is unavailable.
func renameNoReplaceFallback(old, new string) error {
	return publishFallback(old, new, nil)
}

// publishFallback checks for an existing destination for useful collision errors,
// but never publishes: a check followed by rename cannot enforce no-replace.
func publishFallback(old, new string, beforePublish func()) error {
	if _, err := os.Lstat(new); err == nil {
		return &os.LinkError{Op: "rename", Old: old, New: new, Err: os.ErrExist}
	} else if !os.IsNotExist(err) {
		return err
	}
	if beforePublish != nil {
		beforePublish()
	}
	return &os.LinkError{Op: "rename", Old: old, New: new, Err: errors.ErrUnsupported}
}
