//go:build unix && !linux

package main

import "errors"

func adoptFrom(string, string) error {
	return errors.New("stack data is moved on Linux only")
}
