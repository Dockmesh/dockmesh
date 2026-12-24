//go:build !linux

package linkguard

import "os"

func descriptorPath(*os.File) (string, bool, error) { return "", false, nil }
