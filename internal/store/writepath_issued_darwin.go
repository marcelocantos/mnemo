// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package store

/*
#include <unistd.h>

// Layout matches sqlite3_vfs in the go-sqlite3 amalgamation this package
// links. Only the fields through xNextSystemCall are named; that is the
// whole of VFS version 3, which is what unixSetSystemCall requires.
typedef struct sqlite3_vfs sqlite3_vfs;
typedef void (*sqlite3_syscall_ptr)(void);
typedef long long sqlite3_int64;

struct sqlite3_vfs {
	int iVersion;
	int szOsFile;
	int mxPathname;
	sqlite3_vfs *pNext;
	const char *zName;
	void *pAppData;
	int (*xOpen)(sqlite3_vfs*, const char*, void*, int, int*);
	int (*xDelete)(sqlite3_vfs*, const char*, int);
	int (*xAccess)(sqlite3_vfs*, const char*, int, int*);
	int (*xFullPathname)(sqlite3_vfs*, const char*, int, char*);
	void *(*xDlOpen)(sqlite3_vfs*, const char*);
	void (*xDlError)(sqlite3_vfs*, int, char*);
	void (*(*xDlSym)(sqlite3_vfs*, void*, const char*))(void);
	void (*xDlClose)(sqlite3_vfs*, void*);
	int (*xRandomness)(sqlite3_vfs*, int, char*);
	int (*xSleep)(sqlite3_vfs*, int);
	int (*xCurrentTime)(sqlite3_vfs*, double*);
	int (*xGetLastError)(sqlite3_vfs*, int, char*);
	int (*xCurrentTimeInt64)(sqlite3_vfs*, sqlite3_int64*);
	int (*xSetSystemCall)(sqlite3_vfs*, const char*, sqlite3_syscall_ptr);
	sqlite3_syscall_ptr (*xGetSystemCall)(sqlite3_vfs*, const char*);
	const char *(*xNextSystemCall)(sqlite3_vfs*, const char*);
};

extern sqlite3_vfs *sqlite3_vfs_find(const char *zVfsName);

static ssize_t (*writepath_orig_pwrite)(int, const void *, size_t, off_t);
static ssize_t (*writepath_orig_write)(int, const void *, size_t);
static unsigned long long writepath_pwrite_bytes;
static unsigned long long writepath_write_bytes;
static int writepath_issued_installed;

static ssize_t writepath_counting_pwrite(int fd, const void *buf, size_t n, off_t off) {
	ssize_t r = writepath_orig_pwrite(fd, buf, n, off);
	if (r > 0) {
		__atomic_fetch_add(&writepath_pwrite_bytes, (unsigned long long)r, __ATOMIC_RELAXED);
	}
	return r;
}

static ssize_t writepath_counting_write(int fd, const void *buf, size_t n) {
	ssize_t r = writepath_orig_write(fd, buf, n);
	if (r > 0) {
		__atomic_fetch_add(&writepath_write_bytes, (unsigned long long)r, __ATOMIC_RELAXED);
	}
	return r;
}

// installSQLiteIssuedCounter points SQLite's unix VFS "pwrite" and "write"
// slots at the counters above. The bytes counted are the ones SQLite asks
// the kernel to write. mmap writeback of the WAL index is not a pwrite,
// so it stays out of the total.
//
// Both slots or neither: it counts as installed only with both hooks in,
// and a refusal of the second takes the first out again. Otherwise a later
// call would save the wrapper as the original, and the next pwrite recurses.
static int installSQLiteIssuedCounter(void) {
	sqlite3_vfs *vfs;
	sqlite3_syscall_ptr orig_pwrite, orig_write;
	if (writepath_issued_installed) {
		return 0;
	}
	vfs = sqlite3_vfs_find(0);
	// An older VFS ends before the system-call fields.
	if (vfs == 0 || vfs->iVersion < 3 || vfs->xGetSystemCall == 0 || vfs->xSetSystemCall == 0) {
		return 1;
	}
	orig_pwrite = vfs->xGetSystemCall(vfs, "pwrite");
	if (orig_pwrite == 0) {
		return 2;
	}
	orig_write = vfs->xGetSystemCall(vfs, "write");
	if (orig_write == 0) {
		return 5;
	}
	writepath_orig_pwrite = (ssize_t (*)(int, const void *, size_t, off_t))orig_pwrite;
	writepath_orig_write = (ssize_t (*)(int, const void *, size_t))orig_write;
	if (vfs->xSetSystemCall(vfs, "pwrite", (sqlite3_syscall_ptr)writepath_counting_pwrite) != 0) {
		return 3;
	}
	if (vfs->xSetSystemCall(vfs, "write", (sqlite3_syscall_ptr)writepath_counting_write) != 0) {
		vfs->xSetSystemCall(vfs, "pwrite", orig_pwrite);
		return 4;
	}
	writepath_issued_installed = 1;
	return 0;
}

static unsigned long long sqliteIssuedPwrite(void) {
	return __atomic_load_n(&writepath_pwrite_bytes, __ATOMIC_RELAXED);
}

static unsigned long long sqliteIssuedWrite(void) {
	return __atomic_load_n(&writepath_write_bytes, __ATOMIC_RELAXED);
}
*/
import "C"
import "fmt"

// sqliteIssued is how many bytes SQLite has passed to pwrite and write
// since the counter was installed. The two are separate because the unix
// VFS writes page data through pwrite when pread/pwrite exist, and write
// is the other slot in the same table.
type sqliteIssued struct {
	Pwrite uint64
	Write  uint64
}

func installSQLiteIssuedCounter() error {
	switch rc := C.installSQLiteIssuedCounter(); rc {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("sqlite issued counter: default VFS has no system-call table")
	case 2:
		return fmt.Errorf("sqlite issued counter: pwrite slot is empty")
	case 3:
		return fmt.Errorf("sqlite issued counter: pwrite hook was refused")
	case 4:
		return fmt.Errorf("sqlite issued counter: write hook was refused")
	case 5:
		return fmt.Errorf("sqlite issued counter: write slot is empty")
	default:
		return fmt.Errorf("sqlite issued counter: install returned %d", int(rc))
	}
}

func readSQLiteIssued() sqliteIssued {
	return sqliteIssued{
		Pwrite: uint64(C.sqliteIssuedPwrite()),
		Write:  uint64(C.sqliteIssuedWrite()),
	}
}
