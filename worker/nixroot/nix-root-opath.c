// nix-root-opath.so — an LD_PRELOAD shim for the devenv environment
// preparation only (ADR-0093; docs/compatibility/TOOLCHAINS.md devenv rows).
//
// devenv 2.x embeds Nix, whose evaluator opens "/" read-only while building
// its eval state (openFileReadonly: O_RDONLY|O_CLOEXEC, no O_DIRECTORY — the
// first version of this shim required O_DIRECTORY and never fired, Actions
// run 48129085123). Under the
// preparation's Landlock sandbox nothing grants read on "/" (and nono will not
// grant it: a read of "/" is recursive), so devenv failed with
// `opening file "/": Permission denied` in every run. Upstream Nix retries
// that open with a traverse-only descriptor; this shim does the same for the
// embedded copy: when, and only when, a read-only open of exactly "/" fails
// with EACCES, it retries with O_PATH|O_DIRECTORY. An O_PATH descriptor can
// be used as the dirfd of openat() (which Landlock still checks per path) but
// cannot list or read anything itself, so the shim grants nothing new.
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <string.h>
#include <sys/types.h>

static int is_root_dir_open(const char *path, int flags) {
    return path != NULL && strcmp(path, "/") == 0 &&
           (flags & O_ACCMODE) == O_RDONLY && (flags & (O_CREAT | O_TRUNC)) == 0;
}

static int retry_opath(int dirfd, const char *path, int flags) {
    int (*real_openat)(int, const char *, int, ...) =
        (int (*)(int, const char *, int, ...))dlsym(RTLD_NEXT, "openat");
    if (real_openat == NULL) {
        errno = EACCES;
        return -1;
    }
    int fd = real_openat(dirfd, path, O_PATH | O_DIRECTORY | (flags & O_CLOEXEC));
    if (fd < 0) {
        errno = EACCES;
    }
    return fd;
}

static mode_t mode_arg(int flags, va_list ap) {
    if ((flags & O_CREAT) != 0 || (flags & O_TMPFILE) == O_TMPFILE) {
        return (mode_t)va_arg(ap, int);
    }
    return 0;
}

#define WRAP_OPEN(name)                                                        \
    int name(const char *path, int flags, ...) {                               \
        va_list ap;                                                            \
        va_start(ap, flags);                                                   \
        mode_t mode = mode_arg(flags, ap);                                     \
        va_end(ap);                                                            \
        int (*real)(const char *, int, ...) =                                  \
            (int (*)(const char *, int, ...))dlsym(RTLD_NEXT, #name);          \
        int fd = real(path, flags, mode);                                      \
        if (fd < 0 && errno == EACCES && is_root_dir_open(path, flags)) {      \
            return retry_opath(AT_FDCWD, path, flags);                         \
        }                                                                      \
        return fd;                                                             \
    }

#define WRAP_OPENAT(name)                                                      \
    int name(int dirfd, const char *path, int flags, ...) {                    \
        va_list ap;                                                            \
        va_start(ap, flags);                                                   \
        mode_t mode = mode_arg(flags, ap);                                     \
        va_end(ap);                                                            \
        int (*real)(int, const char *, int, ...) =                             \
            (int (*)(int, const char *, int, ...))dlsym(RTLD_NEXT, #name);     \
        int fd = real(dirfd, path, flags, mode);                               \
        if (fd < 0 && errno == EACCES && is_root_dir_open(path, flags)) {      \
            return retry_opath(dirfd, path, flags);                            \
        }                                                                      \
        return fd;                                                             \
    }

WRAP_OPEN(open)
WRAP_OPEN(open64)
WRAP_OPENAT(openat)
WRAP_OPENAT(openat64)

// _FORTIFY_SOURCE builds call these for non-constant flags.
int __open_2(const char *path, int flags) { return open(path, flags); }
int __open64_2(const char *path, int flags) { return open64(path, flags); }
int __openat_2(int dirfd, const char *path, int flags) { return openat(dirfd, path, flags); }
int __openat64_2(int dirfd, const char *path, int flags) { return openat64(dirfd, path, flags); }
