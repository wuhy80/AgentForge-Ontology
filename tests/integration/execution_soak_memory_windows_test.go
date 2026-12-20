package integration_test

import (
	"math"
	"os"
	"strconv"
	"syscall"
	"testing"
	"unsafe"
)

var soakGetProcessMemoryInfo = syscall.NewLazyDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// PROCESS_MEMORY_COUNTERS uses DWORD for the first two fields and SIZE_T thereafter.
type soakProcessMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

func init() {
	readSoakWorkingSet = windowsSoakWorkingSet
}

func windowsSoakWorkingSet(pid int) (uint64, error) {
	if pid <= 0 || uint64(pid) > math.MaxUint32 {
		return 0, syscall.EINVAL
	}
	// LazyProc.Call panics if the entry point cannot be resolved.
	if err := soakGetProcessMemoryInfo.Find(); err != nil {
		return 0, err
	}
	handle, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, err
	}
	defer syscall.CloseHandle(handle)

	var counters soakProcessMemoryCounters
	counters.cb = uint32(unsafe.Sizeof(counters))
	ok, _, err := soakGetProcessMemoryInfo.Call(uintptr(handle), uintptr(unsafe.Pointer(&counters)), uintptr(counters.cb))
	if ok == 0 {
		return 0, err
	}
	return uint64(counters.workingSetSize), nil
}

func TestExecutionSoakWorkingSetCurrentProcess(t *testing.T) {
	got, err := readSoakWorkingSet(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if got == 0 {
		t.Fatal("expected a positive working set for the test process")
	}
}

func TestExecutionSoakWorkingSetInvalidPID(t *testing.T) {
	pids := []int{0, -1}
	if strconv.IntSize == 64 {
		// Truncating this PID to a DWORD would select the test process.
		pids = append(pids, int(1<<32+int64(os.Getpid())))
	}
	for _, pid := range pids {
		if got, err := readSoakWorkingSet(pid); err == nil || got != 0 {
			t.Errorf("readSoakWorkingSet(%d) = (%d, %v), want (0, error)", pid, got, err)
		}
	}
}
