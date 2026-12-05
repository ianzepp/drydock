//go:build !linux && !darwin

package gitstore

import "errors"

func renameNoReplace(old, new string) error {
	return errors.New("atomic repository publication is unsupported on this platform")
}
