//go:build !windows

package main

import (
	"os"
	"syscall"
)

func hasMultipleHardlinks(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return false
	}
	return st.Nlink >= 2
}
