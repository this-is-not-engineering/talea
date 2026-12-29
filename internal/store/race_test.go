//go:build race

package store

// The race detector makes SQLite, which is Go code, many times slower.
const slow = 10
