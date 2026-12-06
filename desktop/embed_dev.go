//go:build dev

package main

// isProdBuild marks a dev build: shell resolution may fall back to the
// working directory for local iteration.
const isProdBuild = false

// A dev build runs the shells out of the source tree, so there is
// nothing to unpack.
func extractShell(string) (string, error) {
	return "", nil
}
