//go:build linux || darwin

package main

import "runtime/debug"

func limitParser() error {
	debug.SetMemoryLimit(512 << 20)
	return nil
}
