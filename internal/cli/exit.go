package cli

import "fmt"

// ExitError makes Execute return Code as the process exit code without
// printing an error line. Commands use it when the exit code is the result
// (a harness's exit code) rather than a failure to report.
type ExitError struct {
	Code int
}

// Error implements error.
func (e *ExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.Code)
}
