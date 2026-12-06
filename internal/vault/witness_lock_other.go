//go:build !unix && !js

package vault

import (
	"errors"
	"os"
)

// The witness runs on Unix only; elsewhere it refuses rather than run unlocked.
func lockExclusive(*os.File) error { return errors.New("the witness needs a Unix file lock") }

func SameFilesystem(string, string) bool { return false }
