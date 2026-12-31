//go:build release

package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

// resident is the memory a process holds now. ps would say so too, but a
// sandboxed run may not start it.
func resident(pid int) (int64, error) {
	const procInfo, pidInfo, taskInfo = 336, 2, 4 // <sys/syscall.h>, <sys/proc_info.h>
	var info struct {                             // struct proc_taskinfo
		virtual, resident uint64
		_                 [80]byte
	}
	n, _, errno := syscall.Syscall6(procInfo, pidInfo, uintptr(pid), taskInfo, 0, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if errno != 0 || n != unsafe.Sizeof(info) {
		return 0, fmt.Errorf("proc_pidinfo of %d: %d bytes, %w", pid, n, errno)
	}
	return int64(info.resident), nil
}
