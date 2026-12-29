package db

// The metrics of checks.md, "Metrics".
var (
	Checks           = counter("tal_checks_total", "result")
	CheckWaitSeconds = metric("tal_check_wait_seconds", "histogram", []float64{1, 5, 20, 60, 300, 1800, 7200})
)
