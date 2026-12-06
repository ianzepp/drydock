//go:build (!linux && !darwin) || gitstore_fallback

package gitstore

// The gitstore_fallback tag also selects this implementation for regression tests.
func renameNoReplace(old, new string) error {
	return renameNoReplaceFallback(old, new)
}
