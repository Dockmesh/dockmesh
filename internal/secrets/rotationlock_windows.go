package secrets

import "os"

// lockFile does nothing: the server and its CLI only run together on Unix.
func lockFile(*os.File) error { return nil }
