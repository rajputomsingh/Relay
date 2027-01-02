package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// A shell can set TERM even when its console prints escape sequences literally.
func supportsANSI(out *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(out.Fd()), &mode) == nil &&
		mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0
}
