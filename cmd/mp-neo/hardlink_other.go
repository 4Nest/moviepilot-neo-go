//go:build windows

package main

import "os"

func hasMultipleHardlinks(_ os.FileInfo) bool {
	return false
}
