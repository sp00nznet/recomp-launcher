package main

import (
	"io/fs"
	"syscall"
	"time"
)

// arrived: when the file last changed in any way, which copying, moving or
// unpacking it here does; its date of writing can be set back, this can't.
func arrived(info fs.FileInfo) time.Time {
	return time.Unix(info.Sys().(*syscall.Stat_t).Ctimespec.Unix())
}
