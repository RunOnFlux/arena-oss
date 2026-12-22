//go:build !linux

package nodereport

// Report is measured on Linux only: the probe runs on Flux nodes.
type Report struct{}

const ExitArg = "--exit"

func Measure(string, string) Report { return Report{} }
