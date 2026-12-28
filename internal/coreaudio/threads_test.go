//go:build darwin

package coreaudio

import (
	"os"
	"unsafe"

	"github.com/ebitengine/purego"
)

// numThreads asks the kernel for the process's thread count.
func numThreads() int {
	sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "proc_pidinfo")
	if err != nil {
		return 0
	}
	var info struct { // proc_taskinfo
		_       [6]uint64
		_       [9]int32
		threads int32
		_       [2]int32
	}
	const taskInfo = 4
	purego.SyscallN(sym, uintptr(os.Getpid()), taskInfo, 0, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	return int(info.threads)
}
