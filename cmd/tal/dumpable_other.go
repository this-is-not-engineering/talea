//go:build !linux

package main

// undumpable is only on Linux. A build for another system is for tests.
func undumpable() error { return nil }
