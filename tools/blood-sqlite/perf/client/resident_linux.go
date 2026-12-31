//go:build release

package main

import (
	"fmt"
	"os"
)

// resident is the memory a process holds now.
func resident(pid int) (int64, error) {
	text, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0, err
	}
	var virtual, pages int64
	if _, err := fmt.Sscan(string(text), &virtual, &pages); err != nil {
		return 0, err
	}
	return pages * int64(os.Getpagesize()), nil
}
