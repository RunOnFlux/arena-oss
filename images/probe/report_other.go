//go:build !linux

package main

// Report is measured on Linux only: the probe runs on Flux nodes.
type Report struct{}

const exitArg = "--exit"

func measure(string, string) Report { return Report{} }
