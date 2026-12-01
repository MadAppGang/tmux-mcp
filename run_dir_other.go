//go:build !unix

package main

import "os"

// ownedByThisUser cannot read an owner here, so it answers no, and the startup
// sweep leaves every directory alone.
func ownedByThisUser(os.FileInfo) bool { return false }
