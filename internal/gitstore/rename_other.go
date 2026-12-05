//go:build !linux && !darwin

package gitstore

func renameNoReplace(old, new string) error {
	return renameNoReplaceFallback(old, new)
}
