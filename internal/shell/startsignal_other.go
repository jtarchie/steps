//go:build !unix

package shell

import "os"

// readyByte is never asked: no fence applies off unix (sandbox_other.go refuses).
func readyByte(*os.File) bool { return false }
