//go:build !windows

package handler

import "syscall"

// O_NONBLOCK lets the descriptor check reject a FIFO without waiting for a writer.
const openUploadExtraFlags = syscall.O_NONBLOCK
