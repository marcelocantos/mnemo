// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build writepathlens && darwin

package store

/*
#include <libproc.h>
#include <sys/resource.h>
*/
import "C"
import (
	"fmt"
	"os"
	"unsafe"
)

// diskCounters is one sample of this process's lifetime disk counters.
// LogicalWrites is ri_logical_writes. DiskioWritten is
// ri_diskio_byteswritten, which stays 0 while the kernel has not flushed.
type diskCounters struct {
	LogicalWrites uint64 `json:"logical_writes"`
	DiskioWritten uint64 `json:"diskio_byteswritten"`
}

func readDiskCounters() (diskCounters, error) {
	var ri C.struct_rusage_info_v4
	rc := C.proc_pid_rusage(C.int(os.Getpid()), C.RUSAGE_INFO_V4,
		(*C.rusage_info_t)(unsafe.Pointer(&ri)))
	if rc != 0 {
		return diskCounters{}, fmt.Errorf("proc_pid_rusage: %d", int(rc))
	}
	return diskCounters{
		LogicalWrites: uint64(ri.ri_logical_writes),
		DiskioWritten: uint64(ri.ri_diskio_byteswritten),
	}, nil
}
