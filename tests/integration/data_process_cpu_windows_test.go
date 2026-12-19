package integration_test

import (
	"syscall"
	"time"
)

func init() {
	readDataProcessCPU = windowsDataProcessCPU
}

func windowsDataProcessCPU(pid int) (time.Duration, error) {
	handle, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(handle)
	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	// These two FILETIMEs are durations in 100 ns units, not timestamps.
	ticks := func(f syscall.Filetime) uint64 {
		return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime)
	}
	return time.Duration(ticks(kernel)+ticks(user)) * 100 * time.Nanosecond, nil
}
