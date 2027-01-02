//go:build !windows

package main

import "os"

func supportsANSI(_ *os.File) bool {
	return os.Getenv("TERM") != "" || os.Getenv("WT_SESSION") != ""
}
