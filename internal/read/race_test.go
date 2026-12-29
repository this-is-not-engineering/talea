//go:build race

package read

// The race detector makes SQLite and regexp many times slower.
const slow = 10
