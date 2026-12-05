package gitstore

import "os"

// renameNoReplaceFallback publishes a directory without replacing an existing
// destination. Lstat distinguishes a present path (including a dangling
// symlink) from a missing one; os.Rename then moves the source into place.
func renameNoReplaceFallback(old, new string) error {
	if _, err := os.Lstat(new); err == nil {
		return &os.PathError{Op: "rename", Path: new, Err: os.ErrExist}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(old, new)
}
