//go:build !linux

package main

import "errors"

func launchHarness([]string) error {
	return errors.New("harness launch must run inside the Linux T3 container")
}

func launchCommand(string, string, string, []string) error {
	return errors.New("activate must run inside the Linux T3 container")
}
