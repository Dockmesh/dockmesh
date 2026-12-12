package pki

import "os"

// ChownLike does nothing on Windows.
func ChownLike(*os.File, string) error { return nil }

const oSafeRead = 0
