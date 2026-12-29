// Package fault marks the points at which a test may stop the program.
package fault

// Hook is nil outside the tests. A test may kill the process or wait in it.
var Hook func(name string)

// Point calls Hook, if a test has set one.
func Point(name string) {
	if Hook != nil {
		Hook(name)
	}
}
