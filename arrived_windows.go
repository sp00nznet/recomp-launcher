package main

import (
	"io/fs"
	"syscall"
	"time"
)

// arrived: when the file was made in this folder. Copying one in keeps its old
// date of writing, not this one.
func arrived(info fs.FileInfo) time.Time {
	return time.Unix(0, info.Sys().(*syscall.Win32FileAttributeData).CreationTime.Nanoseconds())
}
