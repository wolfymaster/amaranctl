//go:build !windows

package main

import (
	"errors"
	"time"
)

var errWindowsOnly = errors.New("Bluetooth control is only implemented for Windows (WinRT) in this build")

func sendCommands(*config, func(uint32) error, []command, time.Duration) error {
	return errWindowsOnly
}

func queryStatus(*config, func(uint32) error, []uint16, time.Duration) (map[uint16]lightState, error) {
	return nil, errWindowsOnly
}

func newDialer(*config, func(uint32) error, time.Duration) (dialFunc, error) {
	return nil, errWindowsOnly
}

func scanAndPrint(*config, time.Duration) error { return errWindowsOnly }
