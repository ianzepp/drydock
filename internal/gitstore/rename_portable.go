package gitstore

import "os"

// renameNoReplaceFallback publishes a directory on platforms without an
// exclusive rename primitive. os.Mkdir reserves the destination name
// atomically, so a destination created concurrently before publication makes
// the reservation fail and one created afterwards finds the name taken. The
// rename then only ever replaces the empty directory reserved by this call,
// never a directory another caller created.
func renameNoReplaceFallback(old, new string) error {
	return publishFallback(old, new, nil)
}

// publishFallback reserves new and renames old into it. beforePublish runs
// between the reservation and the rename so tests can exercise that window.
// When publication fails the reservation is released, leaving any foreign
// content in place.
func publishFallback(old, new string, beforePublish func()) error {
	if err := os.Mkdir(new, 0700); err != nil {
		if os.IsExist(err) {
			return &os.PathError{Op: "rename", Path: new, Err: os.ErrExist}
		}
		return err
	}
	if beforePublish != nil {
		beforePublish()
	}
	if err := renameReserved(old, new); err != nil {
		os.Remove(new)
		return err
	}
	return nil
}
