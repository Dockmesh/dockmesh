package secrets

import "os"

const oNoFollow = 0

// lockFile does nothing: the server and its CLI only run together on Unix.
func lockFile(*os.File) error { return nil }
