//go:build !unix

package proc

// Rename is a no-op on platforms whose process listings do not take the name
// from argv[0]. The role names remain available to the entry points so the
// call sites need no build tags of their own.
func Rename(string) {}
