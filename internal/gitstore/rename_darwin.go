//go:build !gitstore_fallback

package gitstore

import "golang.org/x/sys/unix"

func renameNoReplace(old, new string) error {
	return unix.RenamexNp(old, new, unix.RENAME_EXCL)
}
