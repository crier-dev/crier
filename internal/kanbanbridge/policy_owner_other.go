//go:build !unix

package kanbanbridge

import "os"

// checkPolicyOwner is a no-op on platforms without ownership metadata; the
// permission-bit check in LoadPolicy still applies.
func checkPolicyOwner(path string, info os.FileInfo) error { return nil }
