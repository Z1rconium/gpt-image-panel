package main

/*
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/landlock.h>
#include <linux/seccomp.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

static int allow_read_path(int ruleset, const char *path, uint64_t rights) {
	int fd = open(path, O_PATH | O_CLOEXEC);
	if (fd == -1) {
		return errno == ENOENT ? 0 : -1;
	}
	struct stat info;
	int result = fstat(fd, &info);
	if (result == 0) {
		if (!S_ISDIR(info.st_mode)) {
			rights &= ~LANDLOCK_ACCESS_FS_READ_DIR;
		}
		struct landlock_path_beneath_attr rule = {
			.allowed_access = rights,
			.parent_fd = fd,
		};
		result = syscall(SYS_landlock_add_rule, ruleset, LANDLOCK_RULE_PATH_BENEATH, &rule, 0);
	}
	int saved_errno = errno;
	close(fd);
	errno = saved_errno;
	return result;
}

static int restrict_svg_files(const char *exe) {
	int abi = syscall(SYS_landlock_create_ruleset, NULL, 0, LANDLOCK_CREATE_RULESET_VERSION);
	if (abi < 1) {
		return -1;
	}
	struct landlock_ruleset_attr attr = {
		// ABI 1 handles execute, read, write, remove, and create.
		.handled_access_fs = (LANDLOCK_ACCESS_FS_MAKE_SYM << 1) - 1,
	};
	if (abi >= 2) {
		attr.handled_access_fs |= LANDLOCK_ACCESS_FS_REFER;
	}
	if (abi >= 3) {
		// TRUNCATE (bit 14) is available starting at ABI 3.
		attr.handled_access_fs |= 1ULL << 14;
	}
	int ruleset = syscall(SYS_landlock_create_ruleset, &attr, sizeof(attr.handled_access_fs), 0);
	if (ruleset < 0) {
		return -1;
	}

	const uint64_t read = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_READ_DIR;
	const uint64_t load = read | LANDLOCK_ACCESS_FS_EXECUTE;
	const char *lib_paths[] = { "/lib", "/lib64", "/usr/lib", "/usr/lib64" };
	const char *font_paths[] = {
		"/etc/fonts", "/usr/share/fonts", "/usr/local/share/fonts",
		"/usr/share/fontconfig", "/var/cache/fontconfig", "/etc/ld.so.cache",
	};
	int result = allow_read_path(ruleset, exe, load);
	for (size_t i = 0; result == 0 && i < sizeof(lib_paths) / sizeof(lib_paths[0]); i++) {
		result = allow_read_path(ruleset, lib_paths[i], load);
	}
	for (size_t i = 0; result == 0 && i < sizeof(font_paths) / sizeof(font_paths[0]); i++) {
		result = allow_read_path(ruleset, font_paths[i], read);
	}
	if (result == 0) {
		result = syscall(SYS_landlock_restrict_self, ruleset, 0);
	}
	int saved_errno = errno;
	close(ruleset);
	errno = saved_errno;
	return result;
}

#if defined(__x86_64__)
#define SVG_AUDIT_ARCH AUDIT_ARCH_X86_64
#elif defined(__aarch64__)
#define SVG_AUDIT_ARCH AUDIT_ARCH_AARCH64
#endif

#define DENY_SYSCALL(nr) \
	BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, (nr), 0, 1), \
	BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ERRNO | EPERM)

static int restrict_svg_network(void) {
	struct sock_filter instructions[] = {
		BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, arch)),
		BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SVG_AUDIT_ARCH, 1, 0),
		BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS),
		BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, nr)),
#if defined(__x86_64__)
		// Block the alternate x32 syscall ABI from bypassing this filter.
		BPF_JUMP(BPF_JMP | BPF_JSET | BPF_K, 0x40000000, 0, 1),
		BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS),
#endif
		DENY_SYSCALL(SYS_socket),
		DENY_SYSCALL(SYS_connect),
		DENY_SYSCALL(SYS_bind),
		DENY_SYSCALL(SYS_listen),
		DENY_SYSCALL(SYS_accept),
		DENY_SYSCALL(SYS_accept4),
		DENY_SYSCALL(SYS_io_uring_setup),
		DENY_SYSCALL(SYS_ptrace),
		DENY_SYSCALL(SYS_process_vm_readv),
		DENY_SYSCALL(SYS_process_vm_writev),
		DENY_SYSCALL(SYS_pidfd_getfd),
		BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW),
	};
	struct sock_fprog program = {
		.len = sizeof(instructions) / sizeof(instructions[0]),
		.filter = instructions,
	};
	return prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program, 0, 0);
}

static int restrict_svg_privileges(void) {
	return prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0);
}
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"
)

// execSVGWorker replaces the bootstrap process so that every renderer thread
// inherits the filesystem policy, including on kernels without Landlock TSYNC.
func execSVGWorker(args []string, env []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	cExe := C.CString(exe)
	defer C.free(unsafe.Pointer(cExe))

	runtime.LockOSThread()
	if rc, err := C.restrict_svg_privileges(); rc != 0 {
		runtime.UnlockOSThread()
		return fmt.Errorf("SVG no_new_privs: %w", err)
	}
	// Keep this thread locked even on failure after this point. The CLI exits
	// immediately, so a restricted runtime thread is never reused.
	if rc, err := C.restrict_svg_files(cExe); rc != 0 {
		return fmt.Errorf("SVG filesystem sandbox: %w", err)
	}
	if rc, err := C.restrict_svg_network(); rc != 0 {
		return fmt.Errorf("SVG syscall sandbox: %w", err)
	}
	return syscall.Exec(exe, append([]string{exe}, args...), env)
}
