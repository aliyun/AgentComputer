/* Linux-only, single-threaded trusted init/relay/launcher. Protocol version 1.
 * No runtime dependency other than libc; release builds must be static.
 * The owner must supply the pinned bwrap baseline, private mounts and a clean
 * environment. A seccomp mode check alone cannot attest a filter's contents.
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <ifaddrs.h>
#include <inttypes.h>
#include <limits.h>
#include <linux/audit.h>
#include <linux/capability.h>
#include <linux/filter.h>
#include <linux/magic.h>
#include <linux/seccomp.h>
#include <net/if.h>
#include <netinet/in.h>
#include <poll.h>
#include <signal.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <dirent.h>
#include <sys/ioctl.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/statfs.h>
#include <sys/syscall.h>
#include <sys/sysmacros.h>
#include <sys/types.h>
#include <sys/un.h>
#include <sys/wait.h>
#include <termios.h>
#include <time.h>
#include <unistd.h>

#if !defined(__linux__)
#error confine-helper requires Linux
#endif
#if defined(__x86_64__) && !defined(__ILP32__)
#define NATIVE_ARCH AUDIT_ARCH_X86_64
#elif defined(__aarch64__)
#define NATIVE_ARCH AUDIT_ARCH_AARCH64
#else
#error confine-helper supports only native linux/amd64 and linux/arm64
#endif
#if __BYTE_ORDER__ != __ORDER_LITTLE_ENDIAN__
#error confine-helper requires the little-endian ABI
#endif
_Static_assert(sizeof(void *) == 8 && sizeof(long) == 8, "native LP64 ABI required");
_Static_assert(sizeof(ino_t) == 8, "64-bit namespace inode ABI required");
_Static_assert(sizeof(struct sock_filter) == 8, "unexpected classic BPF ABI");
_Static_assert(sizeof(struct seccomp_data) == 64 &&
               offsetof(struct seccomp_data, args) == 16, "unexpected seccomp ABI");
/* These new syscall numbers are shared by the two supported native ABIs. */
#ifndef SYS_clone3
#define SYS_clone3 435
#endif
#ifndef SYS_pidfd_getfd
#define SYS_pidfd_getfd 438
#endif
#ifndef SYS_pidfd_send_signal
#define SYS_pidfd_send_signal 424
#endif
#ifndef SYS_io_uring_setup
#define SYS_io_uring_setup 425
#define SYS_io_uring_enter 426
#define SYS_io_uring_register 427
#endif
#ifndef SYS_open_tree
#define SYS_open_tree 428
#define SYS_move_mount 429
#define SYS_fsopen 430
#define SYS_fsconfig 431
#define SYS_fsmount 432
#endif
#ifndef SYS_fspick
#define SYS_fspick 433
#endif
#ifndef SYS_mount_setattr
#define SYS_mount_setattr 442
#endif
#ifndef SYS_process_madvise
#define SYS_process_madvise 440
#endif
#ifndef SYS_process_mrelease
#define SYS_process_mrelease 448
#endif

#define FAILURE_EXIT 125
#define STARTUP_MS 15000
#define WATCHDOG_MS 5000
#define TERM_MS 2000
#define REAP_MS 3000
#define CONNECT_MS 10000
#define IDLE_MS 60000
#define ACTIVE_MAX 64
#define PENDING_MAX 128
#define BUFFER_SIZE 32768
#define OVERLOAD_MS 1000
#define OVERLOAD_DRAIN_MAX BUFFER_SIZE
#define LINE_SIZE 32
#define FILTER_MAX 384
#define NEW_NAMESPACE_FLAGS UINT32_C(0x7e020080)
#define RET_DENY (SECCOMP_RET_ERRNO | EPERM)
#define RET_NOSYS (SECCOMP_RET_ERRNO | ENOSYS)
#define ARG_LO(i) ((uint32_t)offsetof(struct seccomp_data, args[(i)]))
#define ARG_HI(i) (ARG_LO(i) + 4U)
#define NR_OFFSET ((uint32_t)offsetof(struct seccomp_data, nr))
#define ARCH_OFFSET ((uint32_t)offsetof(struct seccomp_data, arch))

extern char **environ;
static volatile sig_atomic_t interrupted;

static int64_t now_ms(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0)
        _exit(FAILURE_EXIT); /* Namespace init death also kills its descendants. */
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static void signal_handler(int sig)
{
    if (sig != SIGCHLD)
        interrupted = sig;
}

static int trusted_signals(void)
{
    struct sigaction sa;
    const int signals[] = {SIGCHLD, SIGINT, SIGTERM, SIGHUP, SIGQUIT,
                           SIGUSR1, SIGUSR2, SIGALRM, SIGXCPU, SIGXFSZ};
    sigset_t empty;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = signal_handler;
    sigemptyset(&sa.sa_mask);
    for (size_t i = 0; i < sizeof(signals) / sizeof(signals[0]); ++i)
        if (sigaction(signals[i], &sa, NULL) != 0)
            return -1;
    sa.sa_handler = SIG_IGN;
    if (sigaction(SIGPIPE, &sa, NULL) != 0)
        return -1;
    sigemptyset(&empty);
    return sigprocmask(SIG_SETMASK, &empty, NULL);
}

static int launcher_signals(void)
{
    struct sigaction sa;
    sigset_t empty;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = SIG_DFL;
    sigemptyset(&sa.sa_mask);
    for (int sig = 1; sig < NSIG; ++sig) {
        if (sig == SIGKILL || sig == SIGSTOP)
            continue;
        if (sigaction(sig, &sa, NULL) != 0 && errno != EINVAL)
            return -1;
    }
    sigemptyset(&empty);
    return sigprocmask(SIG_SETMASK, &empty, NULL);
}

static int set_fd_flags(int fd, bool nonblock)
{
    int flags = fcntl(fd, F_GETFD);
    if (flags < 0 || fcntl(fd, F_SETFD, flags | FD_CLOEXEC) != 0)
        return -1;
    if (nonblock) {
        flags = fcntl(fd, F_GETFL);
        if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) != 0)
            return -1;
    }
    return 0;
}

static bool keep_fd(int fd, const int *keep, size_t count)
{
    for (size_t i = 0; i < count; ++i)
        if (fd == keep[i])
            return true;
    return false;
}

/* /proc is validated before use. Iterate actual descriptors, not an arbitrary
 * RLIMIT cutoff which could leave an inherited high descriptor behind. */
static int close_except(const int *keep, size_t count, bool stdio)
{
    DIR *dir = opendir("/proc/self/fd");
    struct dirent *entry;
    int result = 0;
    if (!dir)
        return -1;
    int dfd = dirfd(dir);
    errno = 0;
    while ((entry = readdir(dir)) != NULL) {
        char *end;
        long value;
        if (entry->d_name[0] == '.')
            continue;
        errno = 0;
        value = strtol(entry->d_name, &end, 10);
        if (errno || *end || value < 0 || value > INT_MAX) {
            result = -1;
            break;
        }
        int fd = (int)value;
        if (fd == dfd)
            continue;
        if ((stdio && fd <= 2) || keep_fd(fd, keep, count)) {
            if (set_fd_flags(fd, false) != 0) {
                result = -1;
                break;
            }
        } else if (close(fd) != 0) {
            result = -1;
            break;
        }
        errno = 0;
    }
    if (errno)
        result = -1;
    if (closedir(dir) != 0)
        result = -1;
    return result;
}

static int check_stdio(void)
{
    struct stat st;
    for (int fd = 0; fd <= 2; ++fd) {
        if (fstat(fd, &st) != 0)
            return -1;
        if (S_ISREG(st.st_mode) || S_ISFIFO(st.st_mode))
            continue;
        if (!S_ISCHR(st.st_mode))
            return -1;
        if (major(st.st_rdev) == 1 && minor(st.st_rdev) == 3)
            continue;
        struct termios terminal;
        if (ioctl(fd, TCGETS, &terminal) != 0)
            return -1;
    }
    return 0;
}

static int parse_u64(const char *text, uint64_t *value)
{
    uint64_t n = 0;
    if (!*text)
        return -1;
    for (const unsigned char *p = (const unsigned char *)text; *p; ++p) {
        if (*p < '0' || *p > '9' || n > (UINT64_MAX - (*p - '0')) / 10)
            return -1;
        n = n * 10 + (*p - '0');
    }
    *value = n;
    return 0;
}

static bool valid_path(const char *path, size_t max)
{
    size_t n = strnlen(path, max);
    if (n == 0 || n >= max || path[0] != '/')
        return false;
    /* Paths are opaque Linux byte strings, not protocol messages. */
    for (size_t i = 0; i < n; ++i)
        if ((unsigned char)path[i] < 32 || (unsigned char)path[i] == 127)
            return false;
    return true;
}

static bool aliases_stdio(const struct stat *pipe_stat)
{
    struct stat st;
    for (int fd = 0; fd <= 2; ++fd)
        if (fstat(fd, &st) != 0 ||
            (st.st_dev == pipe_stat->st_dev && st.st_ino == pipe_stat->st_ino))
            return true;
    return false;
}

static int check_pipe(int fd, int mode, struct stat *st)
{
    char path[64], link[64];
    int flags = fcntl(fd, F_GETFL);
    if (fd <= 2 || flags < 0 || (flags & O_ACCMODE) != mode ||
        fstat(fd, st) != 0 || !S_ISFIFO(st->st_mode))
        return -1;
    snprintf(path, sizeof(path), "/proc/self/fd/%d", fd);
    ssize_t n = readlink(path, link, sizeof(link) - 1);
    if (n <= 0 || (size_t)n >= sizeof(link) - 1)
        return -1;
    link[n] = '\0';
    if (strncmp(link, "pipe:[", 6) != 0 || link[n - 1] != ']')
        return -1;
    return set_fd_flags(fd, true);
}

static int check_namespaces_mode(const uint64_t owner[6], bool share)
{
    static const char *const names[] = {"user", "mnt", "pid", "net", "ipc", "uts"};
    char path[64], self[32];
    struct stat st, init_st;
    struct statfs fs;
    if (getpid() != 1 || statfs("/proc", &fs) != 0 ||
        (unsigned long)fs.f_type != (unsigned long)PROC_SUPER_MAGIC)
        return -1;
    ssize_t n = readlink("/proc/self", self, sizeof(self));
    if (n != 1 || self[0] != '1')
        return -1;
    for (size_t i = 0; i < 6; ++i) {
        snprintf(path, sizeof(path), "/proc/self/ns/%s", names[i]);
        if (stat(path, &st) != 0 ||
            ((uint64_t)st.st_ino == owner[i]) != (share && i == 3))
            return -1;
        snprintf(path, sizeof(path), "/proc/1/ns/%s", names[i]);
        if (stat(path, &init_st) != 0 || st.st_dev != init_st.st_dev ||
            st.st_ino != init_st.st_ino)
            return -1;
    }
    return 0;
}

static int capabilities_empty(void)
{
    struct __user_cap_header_struct header = {_LINUX_CAPABILITY_VERSION_3, 0};
    struct __user_cap_data_struct data[2];
    memset(data, 0, sizeof(data));
    if (syscall(SYS_capget, &header, data) != 0)
        return -1;
    for (size_t i = 0; i < 2; ++i)
        if (data[i].effective || data[i].permitted || data[i].inheritable)
            return -1;
    for (int cap = 0; cap < 64; ++cap) {
        int bit = prctl(PR_CAPBSET_READ, cap, 0, 0, 0);
        if (bit < 0)
            return errno == EINVAL && cap > CAP_LAST_CAP ? 0 : -1;
        if (bit || prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_IS_SET, cap, 0, 0) != 0)
            return -1;
    }
    return 0;
}

static int inherited_baseline_probe(void)
{
    /* Invalid arguments make the positive (unfiltered) paths harmless. Mode
     * plus these checks is still not a cryptographic attestation of baseline.
     */
    errno = 0;
    if (syscall(SYS_setns, -1, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_unshare, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_ptrace, -1, 0, 0, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_process_vm_readv, -1, NULL, 0, NULL, 0, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_io_uring_setup, 0, NULL) != -1 || errno != EPERM)
        return -1;
    return 0;
}

static int harden_trusted(void)
{
    struct __user_cap_header_struct header = {_LINUX_CAPABILITY_VERSION_3, 0};
    struct __user_cap_data_struct data[2];
    if (prctl(PR_GET_SECCOMP, 0, 0, 0, 0) != SECCOMP_MODE_FILTER ||
        prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1 ||
        inherited_baseline_probe() != 0)
        return -1;
    /* Drop the bounding set before discarding CAP_SETPCAP. If bwrap has already
     * cleared capabilities it must also have cleared the bounding set. */
    for (int cap = 0; cap < 64; ++cap) {
        int bit = prctl(PR_CAPBSET_READ, cap, 0, 0, 0);
        if (bit < 0) {
            if (errno != EINVAL || cap <= CAP_LAST_CAP)
                return -1;
            break;
        }
        if (bit && prctl(PR_CAPBSET_DROP, cap, 0, 0, 0) != 0)
            return -1;
    }
    memset(data, 0, sizeof(data));
    if (prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0) != 0 ||
        syscall(SYS_capset, &header, data) != 0 || capabilities_empty() != 0 ||
        prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) != 0 ||
        prctl(PR_GET_DUMPABLE, 0, 0, 0, 0) != 0 ||
        /* A stopped PID 1 cannot handle SIGTERM; parent death must let the
         * kernel destroy its entire PID namespace without running handlers. */
        prctl(PR_SET_PDEATHSIG, getpid() == 1 ? SIGKILL : SIGTERM, 0, 0, 0) != 0)
        return -1;
    return 0;
}

static int check_loopback(void)
{
    struct if_nameindex *names = if_nameindex();
    struct ifaddrs *addresses = NULL;
    bool ipv4 = false;
    int result = -1;
    if (!names)
        return -1;
    if (!names[0].if_index || strcmp(names[0].if_name, "lo") != 0 ||
        names[1].if_index != 0)
        goto done;
    if (getifaddrs(&addresses) != 0)
        goto done;
    for (struct ifaddrs *p = addresses; p; p = p->ifa_next) {
        if (!p->ifa_name || strcmp(p->ifa_name, "lo") != 0 ||
            (p->ifa_flags & (IFF_UP | IFF_LOOPBACK)) != (IFF_UP | IFF_LOOPBACK))
            goto done;
        if (!p->ifa_addr)
            continue;
        if (p->ifa_addr->sa_family == AF_INET) {
            const struct sockaddr_in *a = (const struct sockaddr_in *)p->ifa_addr;
            if (a->sin_addr.s_addr != htonl(INADDR_LOOPBACK))
                goto done;
            ipv4 = true;
        } else if (p->ifa_addr->sa_family == AF_INET6) {
            const struct sockaddr_in6 *a = (const struct sockaddr_in6 *)p->ifa_addr;
            if (!IN6_IS_ADDR_LOOPBACK(&a->sin6_addr))
                goto done;
        } else if (p->ifa_addr->sa_family != AF_PACKET) {
            goto done;
        }
    }
    /* With exactly one loopback link and no capabilities, no route can have
     * an external next hop. Require IPv4 to be usable by the fixed relay. */
    result = ipv4 ? 0 : -1;
done:
    if (addresses)
        freeifaddrs(addresses);
    if_freenameindex(names);
    return result;
}

struct filter_builder {
    struct sock_filter *code;
    size_t used, capacity;
    bool failed;
};

static void insn(struct filter_builder *b, uint16_t op, uint32_t k,
                 uint8_t jt, uint8_t jf)
{
    if (b->used >= b->capacity) {
        b->failed = true;
        return;
    }
    b->code[b->used++] = (struct sock_filter){op, jt, jf, k};
}

static void load(struct filter_builder *b, uint32_t offset)
{
    insn(b, BPF_LD | BPF_W | BPF_ABS, offset, 0, 0);
}

static void ret(struct filter_builder *b, uint32_t action)
{
    insn(b, BPF_RET | BPF_K, action, 0, 0);
}

static void equal(struct filter_builder *b, uint32_t k, uint8_t jt, uint8_t jf)
{
    insn(b, BPF_JMP | BPF_JEQ | BPF_K, k, jt, jf);
}

static void deny_syscall(struct filter_builder *b, uint32_t nr, uint32_t action)
{
    equal(b, nr, 0, 1);
    ret(b, action);
}

static size_t block_begin(struct filter_builder *b, uint32_t nr)
{
    size_t index = b->used;
    equal(b, nr, 0, 0);
    return index;
}

static void block_end(struct filter_builder *b, size_t index)
{
    size_t skip = b->used - index - 1;
    if (b->failed || skip > UINT8_MAX || index >= b->used) {
        b->failed = true;
        return;
    }
    b->code[index].jf = (uint8_t)skip;
}

static void require_zero_high(struct filter_builder *b, int arg)
{
    load(b, ARG_HI(arg));
    equal(b, 0, 1, 0);
    ret(b, RET_DENY);
}

static void protect_signal_target(struct filter_builder *b, uint32_t nr,
                                  uint32_t relay)
{
    size_t block = block_begin(b, nr);
    require_zero_high(b, 0); /* Denies sign-extended negative destinations. */
    load(b, ARG_LO(0));
    /* The kernel consumes a signed 32-bit PID even if userspace zero-extends
     * it. Reject that alternate encoding of negative/group destinations too. */
    insn(b, BPF_JMP | BPF_JGE | BPF_K, UINT32_C(0x80000000), 0, 1);
    ret(b, RET_DENY);
    insn(b, BPF_JMP | BPF_JGT | BPF_K, 1, 1, 0);
    ret(b, RET_DENY);
    equal(b, relay, 0, 1);
    ret(b, RET_DENY);
    ret(b, SECCOMP_RET_ALLOW);
    block_end(b, block);
}

static void protect_mutation_target(struct filter_builder *b, uint32_t nr,
                                    uint32_t relay, int target_arg, int selector)
{
    size_t block = block_begin(b, nr);
    if (selector >= 0) {
        /* setpriority/ioprio_set: only the single-process selector, never
         * an entire UID or process group containing a trusted helper. */
        load(b, ARG_LO(0));
        equal(b, (uint32_t)selector, 1, 0);
        ret(b, RET_DENY);
    }
    require_zero_high(b, target_arg);
    load(b, ARG_LO(target_arg));
    insn(b, BPF_JMP | BPF_JGE | BPF_K, UINT32_C(0x80000000), 0, 1);
    ret(b, RET_DENY);
    equal(b, 1, 0, 1);
    ret(b, RET_DENY);
    equal(b, relay, 0, 1);
    ret(b, RET_DENY);
    ret(b, SECCOMP_RET_ALLOW); /* PID 0 means self for these calls. */
    block_end(b, block);
}

static size_t build_workload_filter_mode(struct sock_filter *code, size_t capacity,
                                         pid_t relay, bool restricted)
{
    struct filter_builder b = {code, 0, capacity, false};
    static const uint32_t denied[] = {
        SYS_pidfd_getfd, SYS_pidfd_send_signal,
        SYS_unshare, SYS_setns, SYS_mount, SYS_umount2, SYS_pivot_root, SYS_chroot,
        SYS_ptrace, SYS_process_vm_readv, SYS_process_vm_writev, SYS_kcmp,
        SYS_process_madvise, SYS_process_mrelease,
        SYS_io_uring_setup, SYS_io_uring_enter, SYS_io_uring_register,
        SYS_open_tree, SYS_move_mount, SYS_fsopen, SYS_fsconfig, SYS_fsmount,
        SYS_fspick, SYS_mount_setattr, SYS_add_key, SYS_keyctl, SYS_request_key,
        SYS_bpf, SYS_userfaultfd, SYS_perf_event_open, SYS_reboot
    };
    load(&b, ARCH_OFFSET);
    equal(&b, NATIVE_ARCH, 1, 0);
    ret(&b, SECCOMP_RET_KILL_PROCESS);
    load(&b, NR_OFFSET);
    /* x32 (and invalid negative numbers) must not bypass native syscall IDs. */
    insn(&b, BPF_JMP | BPF_JGE | BPF_K, UINT32_C(0x40000000), 0, 1);
    ret(&b, SECCOMP_RET_KILL_PROCESS);
    for (size_t i = 0; i < sizeof(denied) / sizeof(denied[0]); ++i)
        deny_syscall(&b, denied[i], RET_DENY);
    deny_syscall(&b, SYS_clone3, RET_NOSYS);

    size_t block;
    if (restricted) {
        deny_syscall(&b, SYS_socketpair, RET_DENY);
        block = block_begin(&b, SYS_socket);
        for (int arg = 0; arg < 3; ++arg)
            require_zero_high(&b, arg);
        load(&b, ARG_LO(0));
        equal(&b, AF_INET, 2, 0);
        equal(&b, AF_INET6, 1, 0);
        ret(&b, RET_DENY);
        load(&b, ARG_LO(1));
        insn(&b, BPF_ALU | BPF_AND | BPF_K,
             ~(uint32_t)(SOCK_NONBLOCK | SOCK_CLOEXEC), 0, 0);
        equal(&b, SOCK_STREAM, 1, 0);
        ret(&b, RET_DENY);
        load(&b, ARG_LO(2));
        equal(&b, 0, 2, 0);
        equal(&b, IPPROTO_TCP, 1, 0);
        ret(&b, RET_DENY);
        ret(&b, SECCOMP_RET_ALLOW);
        block_end(&b, block);
    }

    block = block_begin(&b, SYS_clone);
    require_zero_high(&b, 0);
    load(&b, ARG_LO(0));
    insn(&b, BPF_JMP | BPF_JSET | BPF_K, NEW_NAMESPACE_FLAGS, 0, 1);
    ret(&b, RET_DENY);
    ret(&b, SECCOMP_RET_ALLOW);
    block_end(&b, block);

    block = block_begin(&b, SYS_ioctl);
    load(&b, ARG_LO(1));
    equal(&b, UINT32_C(0x5412), 0, 1); /* TIOCSTI */
    ret(&b, RET_DENY);
    equal(&b, UINT32_C(0x541c), 0, 1); /* TIOCLINUX */
    ret(&b, RET_DENY);
    ret(&b, SECCOMP_RET_ALLOW);
    block_end(&b, block);

    /* A same-UID workload must not SIGSTOP the watchdog or the relay. PID 1
     * and the single-threaded relay are reserved; group signals are refused.
     * Ordinary fork/thread creation and signaling other workload PIDs remain.
     */
    protect_signal_target(&b, SYS_kill, (uint32_t)relay);
    protect_signal_target(&b, SYS_tkill, (uint32_t)relay);
    protect_signal_target(&b, SYS_tgkill, (uint32_t)relay);
    protect_signal_target(&b, SYS_rt_sigqueueinfo, (uint32_t)relay);
    protect_signal_target(&b, SYS_rt_tgsigqueueinfo, (uint32_t)relay);
    /* Same-UID scheduling changes could otherwise put the watchdog into
     * SCHED_IDLE on a saturated CPU. Resource-limit changes also must not
     * corrupt helper operation. Self and other workload PIDs remain usable. */
    protect_mutation_target(&b, SYS_sched_setparam, (uint32_t)relay, 0, -1);
    protect_mutation_target(&b, SYS_sched_setscheduler, (uint32_t)relay, 0, -1);
    protect_mutation_target(&b, SYS_sched_setattr, (uint32_t)relay, 0, -1);
    protect_mutation_target(&b, SYS_sched_setaffinity, (uint32_t)relay, 0, -1);
    protect_mutation_target(&b, SYS_prlimit64, (uint32_t)relay, 0, -1);
    protect_mutation_target(&b, SYS_setpriority, (uint32_t)relay, 1, 0);
    protect_mutation_target(&b, SYS_ioprio_set, (uint32_t)relay, 1, 1);
    ret(&b, SECCOMP_RET_ALLOW);
    return b.failed ? 0 : b.used;
}

static size_t build_workload_filter(struct sock_filter *code, size_t capacity,
                                    pid_t relay)
{
    return build_workload_filter_mode(code, capacity, relay, true);
}

static int install_workload_filter_mode(pid_t relay, bool restricted)
{
    struct sock_filter code[FILTER_MAX];
    size_t n = restricted ? build_workload_filter(code, FILTER_MAX, relay) :
                           build_workload_filter_mode(code, FILTER_MAX, relay, false);
    if (!n || n > USHRT_MAX)
        return -1;
    struct sock_fprog program = {(unsigned short)n, code};
    if (prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1 ||
        capabilities_empty() != 0 ||
        prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program) != 0)
        return -1;
    return 0;
}

static bool permission_denied(int error)
{
    return error == EACCES || error == EPERM;
}

static int inaccessible_fd(pid_t pid, int fd)
{
    char path[80], target[PATH_MAX];
    snprintf(path, sizeof(path), "/proc/%ld/fd/%d", (long)pid, fd);
    errno = 0;
    if (readlink(path, target, sizeof(target)) >= 0 || !permission_denied(errno))
        return -1;
    errno = 0;
    int opened = open(path, O_RDONLY | O_NONBLOCK | O_CLOEXEC);
    if (opened >= 0) {
        close(opened);
        return -1;
    }
    return permission_denied(errno) ? 0 : -1;
}

static int inaccessible_mem(pid_t pid)
{
    char path[64];
    snprintf(path, sizeof(path), "/proc/%ld/mem", (long)pid);
    int fd = open(path, O_RDWR | O_CLOEXEC);
    if (fd >= 0) {
        close(fd);
        return -1;
    }
    return permission_denied(errno) ? 0 : -1;
}

/* Run after closing inherited FDs, with the exact workload filter installed.
 * dumpable=1 models an ordinary exec resetting the workload's dumpability;
 * trusted helpers never exec and remain dumpable=0. Positive controls prevent
 * a missing/broken proc mount or a blanket socket refusal looking like safety.
 */
static int workload_probe(pid_t relay, int owner_fd, int status_fd, int relay_fd)
{
    static const int bad_sockets[][3] = {
        {AF_UNIX, SOCK_STREAM, 0}, {AF_VSOCK, SOCK_STREAM, 0},
        {AF_PACKET, SOCK_RAW, 0}, {AF_NETLINK, SOCK_RAW, 0},
        {AF_INET, SOCK_DGRAM, 0}, {AF_INET6, SOCK_DGRAM, IPPROTO_UDP},
        {AF_INET, SOCK_RAW, IPPROTO_TCP}, {AF_INET, SOCK_STREAM, IPPROTO_UDP},
        {AF_INET, SOCK_STREAM | 0x100, 0}, {AF_INET, SOCK_SEQPACKET, 0}
    };
    if (getppid() != 1 || prctl(PR_SET_DUMPABLE, 1, 0, 0, 0) != 0 ||
        capabilities_empty() != 0 || prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1)
        return -1;
    char link[PATH_MAX];
    if (readlink("/proc/self/fd/0", link, sizeof(link)) < 0)
        return -1;
    int self_mem = open("/proc/self/mem", O_RDONLY | O_CLOEXEC);
    if (self_mem < 0)
        return -1;
    close(self_mem);
    if (inaccessible_fd(1, owner_fd) != 0 || inaccessible_fd(1, status_fd) != 0 ||
        inaccessible_fd(relay, relay_fd) != 0 || inaccessible_mem(1) != 0 ||
        inaccessible_mem(relay) != 0)
        return -1;
    for (int domain = 0; domain < 2; ++domain) {
        for (int bits = 0; bits < 4; ++bits) {
            for (int proto = 0; proto < 2; ++proto) {
                int type = SOCK_STREAM | ((bits & 1) ? SOCK_NONBLOCK : 0) |
                           ((bits & 2) ? SOCK_CLOEXEC : 0);
                int fd = socket(domain ? AF_INET6 : AF_INET, type,
                                proto ? IPPROTO_TCP : 0);
                if (fd < 0)
                    return -1;
                close(fd);
            }
        }
    }
    for (size_t i = 0; i < sizeof(bad_sockets) / sizeof(bad_sockets[0]); ++i) {
        errno = 0;
        int fd = socket(bad_sockets[i][0], bad_sockets[i][1], bad_sockets[i][2]);
        if (fd >= 0) {
            close(fd);
            return -1;
        }
        if (errno != EPERM)
            return -1;
    }
    int pair[2];
    if (socketpair(AF_UNIX, SOCK_STREAM, 0, pair) == 0) {
        close(pair[0]);
        close(pair[1]);
        return -1;
    }
    if (errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_pidfd_getfd, -1, 0, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_clone3, NULL, 0) != -1 || errno != ENOSYS)
        return -1;
    errno = 0;
    if (syscall(SYS_unshare, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_ptrace, -1, 0, 0, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (kill(1, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (kill(relay, 0) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_sched_setaffinity, 1, 0, NULL) != -1 || errno != EPERM)
        return -1;
    errno = 0;
    if (syscall(SYS_prlimit64, relay, 0, NULL, NULL) != -1 || errno != EPERM)
        return -1;
    static const uint32_t new_flags[] = {
        UINT32_C(0x00000080), UINT32_C(0x00020000), UINT32_C(0x02000000),
        UINT32_C(0x04000000), UINT32_C(0x08000000), UINT32_C(0x10000000),
        UINT32_C(0x20000000), UINT32_C(0x40000000)
    };
    for (size_t i = 0; i < sizeof(new_flags) / sizeof(new_flags[0]); ++i) {
        errno = 0;
        long child = syscall(SYS_clone, (unsigned long)(new_flags[i] | SIGCHLD),
                             NULL, NULL, NULL, 0);
        if (child == 0)
            _exit(0);
        if (child != -1 || errno != EPERM)
            return -1;
    }
    /* Verify that normal fork remains available after the added filter. */
    pid_t child = fork();
    if (child < 0)
        return -1;
    if (child == 0)
        _exit(0);
    int status;
    pid_t waited;
    do {
        waited = waitpid(child, &status, 0);
    } while (waited < 0 && errno == EINTR);
    if (waited != child || !WIFEXITED(status) || WEXITSTATUS(status) != 0)
        return -1;
    return prctl(PR_SET_DUMPABLE, 0, 0, 0, 0);
}

struct line_reader {
    char text[LINE_SIZE];
    size_t used;
};

static int line_byte(struct line_reader *line, unsigned char byte)
{
    if (byte == '\n') {
        if (!line->used)
            return -1;
        line->text[line->used] = '\0';
        line->used = 0;
        return 1;
    }
    if (byte < 32 || byte > 126 || line->used >= sizeof(line->text) - 1)
        return -1;
    line->text[line->used++] = (char)byte;
    return 0;
}

static int status_message(int fd, const char *message)
{
    size_t length = strlen(message);
    if (length > 64)
        return -1;
    ssize_t n;
    do {
        n = write(fd, message, length); /* <= PIPE_BUF, nonblocking and atomic. */
    } while (n < 0 && errno == EINTR);
    return n == (ssize_t)length ? 0 : -1;
}

struct ring {
    unsigned char bytes[BUFFER_SIZE];
    size_t start, length;
    bool eof, shut;
};

struct active_connection {
    bool used;
    int tcp, uds;
    int64_t activity;
    struct ring to_uds, to_tcp;
};

struct pending_connection {
    bool used;
    int tcp, uds; /* uds == -1 means an overload response, never an upstream. */
    int64_t deadline;
    size_t sent, drained;
    bool eof, shut;
};

struct relay_state {
    struct active_connection active[ACTIVE_MAX];
    struct pending_connection pending[PENDING_MAX];
    /* One refusal-only FD handles a full pending table without increasing the
     * forwarding quota. While all these slots are occupied, stop accepting;
     * the kernel's fixed listen backlog supplies bounded backpressure. */
    struct pending_connection overload;
    int listener, control;
};

static void close_active(struct active_connection *c)
{
    if (!c->used)
        return;
    close(c->tcp);
    close(c->uds);
    c->used = false;
}

static void close_pending(struct pending_connection *c)
{
    if (!c->used)
        return;
    close(c->tcp);
    if (c->uds >= 0)
        close(c->uds);
    c->used = false;
}

static const char overload_response[] =
    "HTTP/1.1 503 Service Unavailable\r\n"
    "Connection: close\r\n"
    "Content-Length: 0\r\n"
    "X-Confine-Error-Code: connection_limit\r\n\r\n";

static void start_overload(struct pending_connection *p, int tcp)
{
    *p = (struct pending_connection){
        .used = true, .tcp = tcp, .uds = -1, .deadline = now_ms() + OVERLOAD_MS
    };
}

static short pending_events(const struct pending_connection *p)
{
    if (p->uds >= 0)
        return POLLOUT;
    short events = (!p->eof && p->drained < OVERLOAD_DRAIN_MAX) ? POLLIN : 0;
    if (!p->shut)
        events |= POLLOUT;
    return events;
}

static void overload_event(struct pending_connection *p, short events)
{
    if (!p->used)
        return;
    if (now_ms() >= p->deadline || (events & (POLLERR | POLLNVAL))) {
        close_pending(p);
        return;
    }
    /* Closing with unread TCP input can reset a perfectly healthy requester.
     * Discard at most one small block per turn, including bytes arriving after
     * our write-half FIN. Neither input nor output extends the close deadline.
     * Excess bodies/floods are best effort, not an unbounded drain obligation. */
    if ((events & (POLLIN | POLLHUP)) && !p->eof &&
        p->drained < OVERLOAD_DRAIN_MAX) {
        unsigned char discard[4096];
        size_t available = OVERLOAD_DRAIN_MAX - p->drained;
        if (available > sizeof(discard))
            available = sizeof(discard);
        ssize_t n = recv(p->tcp, discard, available, MSG_DONTWAIT);
        if (n > 0)
            p->drained += (size_t)n;
        else if (n == 0)
            p->eof = true;
        else if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
            close_pending(p);
            return;
        }
    }
    if ((events & POLLOUT) && p->sent < sizeof(overload_response) - 1) {
        ssize_t n = send(p->tcp, overload_response + p->sent,
                         sizeof(overload_response) - 1 - p->sent,
                         MSG_DONTWAIT | MSG_NOSIGNAL);
        if (n > 0)
            p->sent += (size_t)n;
        else if (n < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
            close_pending(p);
            return;
        }
    }
    if (p->sent == sizeof(overload_response) - 1 && !p->shut) {
        if (shutdown(p->tcp, SHUT_WR) == 0)
            p->shut = true;
        else if (errno != EINTR) {
            close_pending(p);
            return;
        }
    }
    if (p->shut && p->eof)
        close_pending(p);
}

static bool accept_room(const struct relay_state *state)
{
    if (!state->overload.used)
        return true;
    for (size_t i = 0; i < PENDING_MAX; ++i)
        if (!state->pending[i].used)
            return true;
    return false;
}

static int uds_connect(const char *path)
{
    struct sockaddr_un address;
    memset(&address, 0, sizeof(address));
    address.sun_family = AF_UNIX;
    size_t length = strlen(path);
    if (length >= sizeof(address.sun_path)) {
        errno = ENAMETOOLONG;
        return -1;
    }
    memcpy(address.sun_path, path, length + 1);
    int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    if (fd < 0)
        return -1;
    if (connect(fd, (struct sockaddr *)&address,
                (socklen_t)(offsetof(struct sockaddr_un, sun_path) + length + 1)) != 0 &&
        errno != EINPROGRESS) {
        close(fd);
        return -1;
    }
    return fd;
}

static int socket_connected(int fd)
{
    int error;
    socklen_t length = sizeof(error);
    if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &length) != 0)
        return -1;
    if (error) {
        errno = error;
        return -1;
    }
    return 0;
}

static int relay_handshake(int control, const char *path)
{
    static const char message[] = "CONFINE-READY 1\n";
    unsigned char response[sizeof(message)];
    size_t sent = 0, received = 0;
    bool connected = false;
    int64_t deadline = now_ms() + CONNECT_MS;
    int fd = uds_connect(path);
    if (fd < 0)
        return -1;
    int result = -1;
    while (!interrupted && now_ms() < deadline) {
        struct pollfd fds[] = {
            {control, POLLIN, 0},
            {fd, (!connected || sent < sizeof(message) - 1) ? POLLOUT : POLLIN, 0}
        };
        int n = poll(fds, 2, 100);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            break;
        }
        if (fds[0].revents)
            break; /* Parent EOF or unsolicited data; never accept a new owner. */
        if (!fds[1].revents)
            continue;
        if (!connected) {
            if (socket_connected(fd) != 0)
                break;
            connected = true;
        }
        if (sent < sizeof(message) - 1) {
            ssize_t count = send(fd, message + sent, sizeof(message) - 1 - sent,
                                 MSG_NOSIGNAL);
            if (count > 0)
                sent += (size_t)count;
            else if (count < 0 && errno != EAGAIN && errno != EINTR)
                break;
        } else {
            ssize_t count = recv(fd, response + received, sizeof(response) - received, 0);
            if (count > 0) {
                received += (size_t)count;
                if (received > sizeof(message) - 1 ||
                    memcmp(response, message, received) != 0)
                    break;
            } else if (count == 0) {
                result = received == sizeof(message) - 1 ? 0 : -1;
                break; /* Require owner wrapper to close the handshake connection. */
            } else if (errno != EAGAIN && errno != EINTR) {
                break;
            }
        }
    }
    close(fd);
    return result;
}

static int make_listener(void)
{
    struct sockaddr_in address;
    memset(&address, 0, sizeof(address));
    address.sin_family = AF_INET;
    address.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    address.sin_port = htons(3128);
    int fd = socket(AF_INET, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, IPPROTO_TCP);
    if (fd < 0)
        return -1;
    if (bind(fd, (struct sockaddr *)&address, sizeof(address)) != 0 ||
        listen(fd, PENDING_MAX) != 0) {
        close(fd);
        return -1;
    }
    return fd;
}

static int ring_read(int fd, struct ring *r, int64_t *activity)
{
    if (r->eof || r->length == BUFFER_SIZE)
        return 0;
    size_t end = (r->start + r->length) % BUFFER_SIZE;
    size_t available = BUFFER_SIZE - r->length;
    if (available > BUFFER_SIZE - end)
        available = BUFFER_SIZE - end;
    ssize_t n = recv(fd, r->bytes + end, available, 0);
    if (n > 0) {
        r->length += (size_t)n;
        *activity = now_ms();
    } else if (n == 0) {
        r->eof = true;
    } else if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
        return -1;
    }
    return 0;
}

static int ring_write(int fd, struct ring *r, int64_t *activity)
{
    if (r->length) {
        size_t available = r->length;
        if (available > BUFFER_SIZE - r->start)
            available = BUFFER_SIZE - r->start;
        ssize_t n = send(fd, r->bytes + r->start, available, MSG_NOSIGNAL);
        if (n > 0) {
            r->start = (r->start + (size_t)n) % BUFFER_SIZE;
            r->length -= (size_t)n;
            *activity = now_ms();
        } else if (n < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
            return -1;
        }
    }
    if (r->eof && !r->length && !r->shut) {
        if (shutdown(fd, SHUT_WR) != 0 && errno != ENOTCONN)
            return -1;
        r->shut = true;
    }
    return 0;
}

static void active_event(struct active_connection *c, bool tcp, short events)
{
    if (!c->used)
        return;
    int fd = tcp ? c->tcp : c->uds;
    struct ring *incoming = tcp ? &c->to_uds : &c->to_tcp;
    struct ring *outgoing = tcp ? &c->to_tcp : &c->to_uds;
    if (!tcp && (events & POLLHUP)) {
        /* A fully closed owner cannot consume requests; preserve only its response. */
        c->to_uds.eof = true;
        c->to_uds.length = 0;
        c->to_uds.shut = true;
    }
    if ((events & (POLLERR | POLLNVAL)) ||
        ((events & (POLLIN | POLLHUP)) && ring_read(fd, incoming, &c->activity) != 0) ||
        ring_write(fd, outgoing, &c->activity) != 0 ||
        (c->to_tcp.shut && c->to_uds.shut))
        close_active(c);
}

static int promote_pending(struct relay_state *state, struct pending_connection *p)
{
    for (size_t i = 0; i < ACTIVE_MAX; ++i) {
        struct active_connection *c = &state->active[i];
        if (!c->used) {
            memset(c, 0, sizeof(*c));
            c->tcp = p->tcp;
            c->uds = p->uds;
            c->activity = now_ms();
            c->used = true;
            p->used = false;
            return 0;
        }
    }
    close(p->uds);
    start_overload(p, p->tcp);
    return -1;
}

static int pending_event(struct relay_state *state, struct pending_connection *p,
                         short events)
{
    if (!p->used)
        return 0;
    if (p->uds < 0) {
        overload_event(p, events);
        return 0;
    }
    if ((events & POLLNVAL) || socket_connected(p->uds) != 0)
        return -1; /* Owner failure remains instance-fatal. */
    (void)promote_pending(state, p);
    return 0;
}

static int accept_pending(struct relay_state *state, const char *path)
{
    /* Bound each batch so floods cannot starve the private control channel. */
    for (size_t batch = 0; batch < PENDING_MAX; ++batch) {
        if (!accept_room(state))
            return 0;
        int tcp = accept4(state->listener, NULL, NULL, SOCK_NONBLOCK | SOCK_CLOEXEC);
        if (tcp < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)
                return 0;
            return -1;
        }
        struct pending_connection *slot = NULL;
        bool active_room = false;
        for (size_t i = 0; i < ACTIVE_MAX; ++i)
            if (!state->active[i].used)
                active_room = true;
        for (size_t i = 0; i < PENDING_MAX; ++i)
            if (!state->pending[i].used) {
                slot = &state->pending[i];
                break;
            }
        if (!slot || !active_room) {
            start_overload(slot ? slot : &state->overload, tcp);
            continue;
        }
        int uds = uds_connect(path);
        if (uds < 0) {
            close(tcp);
            /* Losing the owner socket is an instance failure, not just a
             * failed client request. No retry onto a replacement endpoint. */
            return -1;
        }
        *slot = (struct pending_connection){
            .used = true, .tcp = tcp, .uds = uds, .deadline = now_ms() + CONNECT_MS
        };
    }
    return 0;
}

struct poll_ref {
    unsigned char kind; /* 0 control, 1 listener, 2 pending, 3 TCP, 4 UDS, 5 refusal */
    unsigned short slot;
};
#define RELAY_POLL_MAX (3 + PENDING_MAX + 2 * ACTIVE_MAX)

static size_t poll_pending(struct relay_state *state, struct pollfd *fds,
                           struct poll_ref *refs, size_t count, int64_t now)
{
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ?
                                       &state->overload : &state->pending[i];
        if (p->used && now >= p->deadline)
            close_pending(p);
        if (!p->used)
            continue;
        short events = pending_events(p);
        /* A capped drain or an EOF must not spin on HUP/events=0. The absolute
         * deadline still closes the descriptor on the next loop iteration. */
        if (events) {
            fds[count] = (struct pollfd){p->uds < 0 ? p->tcp : p->uds, events, 0};
            refs[count++] = (struct poll_ref){i == PENDING_MAX ? 5 : 2,
                                             (unsigned short)i};
        }
    }
    return count;
}

static int relay_run(int control, const char *path)
{
    /* Fixed storage: 64 pairs of 32KiB buffers, 128 pending FD pairs and one
     * refusal-only FD. Overload responses use a shared literal, no rings. */
    struct relay_state *state = calloc(1, sizeof(*state));
    struct pollfd fds[RELAY_POLL_MAX];
    struct poll_ref refs[RELAY_POLL_MAX];
    int result = FAILURE_EXIT;
    if (!state)
        return result;
    state->control = control;
    state->listener = -1;
    interrupted = 0;
    if (trusted_signals() != 0 || harden_trusted() != 0 || getppid() != 1 ||
        setpgid(0, 0) != 0 || close_except(&control, 1, false) != 0)
        goto done;
    state->listener = make_listener();
    if (state->listener < 0 || relay_handshake(control, path) != 0)
        goto done;
    /* One private seqpacket proves local readiness. It is not a workload FD. */
    if (send(control, "R", 1, MSG_NOSIGNAL) != 1)
        goto done;
    int64_t heartbeat = now_ms();
    while (!interrupted) {
        size_t count = 2;
        fds[0] = (struct pollfd){control, POLLIN, 0};
        refs[0] = (struct poll_ref){0, 0};
        refs[1] = (struct poll_ref){1, 0};
        int64_t now = now_ms();
        count = poll_pending(state, fds, refs, count, now);
        fds[1] = (struct pollfd){accept_room(state) ? state->listener : -1, POLLIN, 0};
        for (size_t i = 0; i < ACTIVE_MAX; ++i) {
            struct active_connection *c = &state->active[i];
            if (c->used && now - c->activity >= IDLE_MS)
                close_active(c);
            if (!c->used)
                continue;
            /* Propagate EOF once the other side's buffered bytes are drained. */
            if (ring_write(c->uds, &c->to_uds, &c->activity) != 0 ||
                ring_write(c->tcp, &c->to_tcp, &c->activity) != 0 ||
                (c->to_uds.shut && c->to_tcp.shut)) {
                close_active(c);
                continue;
            }
            short tcp_events = (!c->to_uds.eof && c->to_uds.length < BUFFER_SIZE) ? POLLIN : 0;
            short uds_events = (!c->to_tcp.eof && c->to_tcp.length < BUFFER_SIZE) ? POLLIN : 0;
            if (c->to_tcp.length)
                tcp_events |= POLLOUT;
            if (c->to_uds.length)
                uds_events |= POLLOUT;
            /* Omit completely backpressured sides; HUP on events=0 would spin. */
            if (tcp_events) {
                fds[count] = (struct pollfd){c->tcp, tcp_events, 0};
                refs[count++] = (struct poll_ref){3, (unsigned short)i};
            }
            if (uds_events) {
                fds[count] = (struct pollfd){c->uds, uds_events, 0};
                refs[count++] = (struct poll_ref){4, (unsigned short)i};
            }
        }
        int n = poll(fds, (nfds_t)count, 100);
        if (n < 0) {
            if (errno == EINTR)
                continue;
            goto done;
        }
        if (fds[0].revents) {
            char byte;
            ssize_t got = recv(control, &byte, 1, 0);
            if (got == 0) {
                result = 0;
                goto done;
            }
            goto done;
        }
        if (fds[1].revents & (POLLERR | POLLHUP | POLLNVAL))
            goto done;
        for (size_t i = 2; i < count; ++i) {
            if (!fds[i].revents)
                continue;
            if (refs[i].kind == 2 || refs[i].kind == 5) {
                struct pending_connection *p = refs[i].kind == 5 ?
                                               &state->overload : &state->pending[refs[i].slot];
                if (pending_event(state, p, fds[i].revents) != 0)
                    goto done;
            } else {
                active_event(&state->active[refs[i].slot], refs[i].kind == 3, fds[i].revents);
            }
        }
        if ((fds[1].revents & POLLIN) && accept_pending(state, path) != 0)
            goto done;
        now = now_ms();
        if (now - heartbeat >= 1000) {
            if (send(control, "H", 1, MSG_NOSIGNAL) != 1)
                goto done;
            heartbeat = now;
        }
    }
done:
    for (size_t i = 0; i < ACTIVE_MAX; ++i)
        close_active(&state->active[i]);
    for (size_t i = 0; i < PENDING_MAX; ++i)
        close_pending(&state->pending[i]);
    close_pending(&state->overload);
    if (state->listener >= 0)
        close(state->listener);
    close(control);
    free(state);
    return result;
}

struct init_state {
    int owner_fd, status_fd, relay_fd, relay_child_fd, child_pipe;
    pid_t relay, child;
    const char *uds_path, *script_path;
    bool managed, share;
    char **argv, **env;
    char *cwd, *workload_data;
    bool isolation_verified, status_valid, relay_ready, ready, authorized, check, stopping;
    bool probe_done, probe_aborted, child_reaped, child_eof, exec_proved, exit_sent;
    int child_status;
    unsigned char child_report[8];
    size_t child_report_length;
    struct stat helper_exe;
    struct line_reader control;
    int64_t startup_deadline, last_ping, relay_heartbeat;
    const char *error;
};

static void fail(struct init_state *s, const char *code)
{
    if (!s->error)
        s->error = code;
    s->stopping = true;
}

static _Noreturn void child_report_error(int fd, int error)
{
    unsigned char report[5];
    uint32_t value = (uint32_t)(error > 0 ? error : EIO);
    report[0] = 'E';
    memcpy(report + 1, &value, sizeof(value));
    size_t sent = 0;
    while (sent < sizeof(report)) {
        ssize_t n = write(fd, report + sent, sizeof(report) - sent);
        if (n > 0)
            sent += (size_t)n;
        else if (n < 0 && errno == EINTR)
            continue;
        else {
            /* Never silently _exit after R: that would be indistinguishable
             * from a quickly exiting exec. A failed report dies by signal. */
            (void)kill(getpid(), SIGKILL);
            for (;;)
                pause();
        }
    }
    _exit(FAILURE_EXIT);
}

/* Common positive controls prove private init FDs/memory are inaccessible while
 * share/unshare retain ordinary UDP and UNIX sockets (no restricted overlay). */
static int common_workload_probe(struct init_state *s)
{
    if (getppid() != 1 || prctl(PR_SET_DUMPABLE, 1, 0, 0, 0) != 0 ||
        inaccessible_fd(1, s->owner_fd) != 0 ||
        inaccessible_fd(1, s->status_fd) != 0 || inaccessible_mem(1) != 0)
        return -1;
    int pair[2];
    if (socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, pair) != 0)
        return -1;
    close(pair[0]);
    close(pair[1]);
    int fd = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0)
        return -1;
    close(fd);
    errno = 0;
    if (kill(1, 0) != -1 || errno != EPERM)
        return -1;
    return prctl(PR_SET_DUMPABLE, 0, 0, 0, 0);
}

static bool restricted_mode(const struct init_state *s)
{
    return !s->managed || s->uds_path != NULL;
}

static _Noreturn void launcher(struct init_state *s, int report_fd, bool probe)
{
    if (launcher_signals() != 0 || setpgid(0, 0) != 0 ||
        prctl(PR_SET_PDEATHSIG, SIGTERM, 0, 0, 0) != 0 || getppid() != 1 ||
        check_stdio() != 0 || capabilities_empty() != 0 ||
        prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1 ||
        close_except(&report_fd, 1, true) != 0 ||
        install_workload_filter_mode(s->relay, restricted_mode(s)) != 0 ||
        (restricted_mode(s) ?
         workload_probe(s->relay, s->owner_fd, s->status_fd, s->relay_child_fd) :
         common_workload_probe(s)) != 0)
        child_report_error(report_fd, EPERM);
    if (probe) {
        if (write(report_fd, "P", 1) != 1)
            child_report_error(report_fd, EIO);
        _exit(0);
    }
    /* Only this byte authorizes interpreting the CLOEXEC EOF. All intentional
     * pre-exec exits send E+errno; signaled/partial/unknown exits are failures.
     */
    if (write(report_fd, "R", 1) != 1)
        child_report_error(report_fd, EIO);
    for (int fd = 0; fd <= 2; ++fd) {
        int flags = fcntl(fd, F_GETFD);
        if (flags < 0 || fcntl(fd, F_SETFD, flags & ~FD_CLOEXEC) != 0)
            child_report_error(report_fd, errno);
    }
    if (s->managed) {
        if (chdir(s->cwd) != 0)
            child_report_error(report_fd, errno);
        execve(s->argv[0], s->argv, s->env);
    } else {
        char *const args[] = {(char *)"/bin/sh", (char *)s->script_path, NULL};
        execve("/bin/sh", args, environ);
    }
    child_report_error(report_fd, errno);
}

static int start_launcher(struct init_state *s, bool probe)
{
    int pipefd[2];
    if (pipe2(pipefd, O_CLOEXEC) != 0)
        return -1;
    if (set_fd_flags(pipefd[0], true) != 0) {
        close(pipefd[0]);
        close(pipefd[1]);
        return -1;
    }
    pid_t child = fork();
    if (child < 0) {
        close(pipefd[0]);
        close(pipefd[1]);
        return -1;
    }
    if (child == 0) {
        close(pipefd[0]);
        launcher(s, pipefd[1], probe);
        _exit(FAILURE_EXIT);
    }
    close(pipefd[1]);
    s->child = child;
    s->child_pipe = pipefd[0];
    s->child_report_length = 0;
    s->child_reaped = false;
    s->child_eof = false;
    return 0;
}

static int child_exit_code(int status)
{
    if (WIFEXITED(status))
        return WEXITSTATUS(status);
    if (WIFSIGNALED(status))
        return 128 + WTERMSIG(status);
    return FAILURE_EXIT;
}

static void emit_exit(struct init_state *s)
{
    if (s->exec_proved && s->child_reaped && !s->exit_sent) {
        char message[64];
        snprintf(message, sizeof(message), "EXIT 1 %d\n", child_exit_code(s->child_status));
        if (status_message(s->status_fd, message) != 0)
            fail(s, "status_blocked");
        s->exit_sent = true;
    }
}

static void reap_children(struct init_state *s)
{
    int status;
    pid_t pid = 0;
    for (size_t batch = 0; batch < 128; ++batch) {
        pid = waitpid(-1, &status, WNOHANG);
        if (pid <= 0)
            break;
        if (pid == s->relay) {
            s->relay = -1;
            if (!s->stopping)
                fail(s, "relay_lost");
        } else if (pid == s->child) {
            s->child_reaped = true;
            s->child_status = status;
        }
    }
    if (pid < 0 && errno != ECHILD && errno != EINTR)
        fail(s, "wait_failed");
}

static void read_child_report(struct init_state *s)
{
    if (s->child_pipe < 0 || s->child_eof)
        return;
    for (;;) {
        unsigned char bytes[16];
        ssize_t n = read(s->child_pipe, bytes, sizeof(bytes));
        if (n > 0) {
            if ((size_t)n > sizeof(s->child_report) - s->child_report_length) {
                fail(s, "launcher_protocol");
                return;
            }
            memcpy(s->child_report + s->child_report_length, bytes, (size_t)n);
            s->child_report_length += (size_t)n;
        } else if (n == 0) {
            s->child_eof = true;
            close(s->child_pipe);
            s->child_pipe = -1;
            return;
        } else if (errno == EINTR) {
            continue;
        } else if (errno == EAGAIN || errno == EWOULDBLOCK) {
            return;
        } else {
            fail(s, "launcher_protocol");
            return;
        }
    }
}

static void resolve_launcher(struct init_state *s)
{
    if (!s->child_eof)
        return;
    if (!s->probe_done) {
        if (!s->child_reaped)
            return;
        if (s->probe_aborted && WIFSIGNALED(s->child_status) &&
            (WTERMSIG(s->child_status) == SIGTERM || WTERMSIG(s->child_status) == SIGKILL) &&
            (s->child_report_length == 0 ||
             (s->child_report_length == 1 && s->child_report[0] == 'P')))
            return;
        if (s->child_report_length != 1 || s->child_report[0] != 'P' ||
            !WIFEXITED(s->child_status) || WEXITSTATUS(s->child_status) != 0) {
            fail(s, "workload_probe_failed");
            return;
        }
        s->probe_done = true;
        s->child = -1;
        s->child_reaped = false;
        s->child_eof = false;
        s->child_report_length = 0;
        return;
    }
    if (!s->authorized || s->child <= 0 || s->exec_proved)
        return;
    if (s->child_report_length == 5 && s->child_report[0] == 'E') {
        fail(s, "workload_probe_failed");
        return;
    }
    if (s->child_report_length == 6 && s->child_report[0] == 'R' &&
        s->child_report[1] == 'E') {
        fail(s, "exec_failed");
        return;
    }
    if (s->child_report_length != 1 || s->child_report[0] != 'R') {
        fail(s, "exec_uncertain");
        return;
    }
    /* EOF alone is NOT success: SIGKILL after R also closes the pipe. A normal
     * exit is conclusive because trusted pre-exec code cannot exit normally
     * without a complete E report. For a live process, a different /proc exe
     * inode proves it really exec'd. The unreaped child cannot have its PID
     * reused. A fast signaled exit without that observation stays uncertain.
     */
    bool proved = s->child_reaped && WIFEXITED(s->child_status);
    if (!s->child_reaped) {
        char path[64];
        struct stat st;
        snprintf(path, sizeof(path), "/proc/%ld/exe", (long)s->child);
        if (stat(path, &st) == 0 &&
            (st.st_dev != s->helper_exe.st_dev || st.st_ino != s->helper_exe.st_ino))
            proved = true;
    }
    if (s->child_reaped && !proved) {
        fail(s, "exec_uncertain");
        return;
    }
    if (proved) {
        if (status_message(s->status_fd, "EXEC 1\n") != 0) {
            fail(s, "status_blocked");
            return;
        }
        s->exec_proved = true;
    }
}

static void control_line(struct init_state *s, const char *line)
{
    if (strcmp(line, "PING 1") == 0) {
        int64_t now = now_ms();
        if (now - s->last_ping >= WATCHDOG_MS) {
            fail(s, "owner_lost");
            return;
        }
        s->last_ping = now;
        if (status_message(s->status_fd, "PONG 1\n") != 0)
            fail(s, "status_blocked");
    } else if (strcmp(line, "STOP 1") == 0) {
        if (s->managed)
            s->stopping = true;
        else
            fail(s, "owner_lost");
    } else if (strcmp(line, "GO 1") == 0 || strcmp(line, "CHECK 1") == 0) {
        if (!s->ready || s->authorized || s->stopping) {
            fail(s, "control_invalid");
            return;
        }
        s->authorized = true;
        s->check = line[0] == 'C';
        /* Authorization is staged until queued input and liveness are checked. */
    } else {
        fail(s, "control_invalid");
    }
}

static bool read_control(struct init_state *s)
{
    size_t total = 0;
    while (!s->stopping && total < 4096) {
        unsigned char bytes[256];
        ssize_t n = read(s->owner_fd, bytes, sizeof(bytes));
        if (n > 0) {
            total += (size_t)n;
            for (ssize_t i = 0; i < n; ++i) {
                int result = line_byte(&s->control, bytes[i]);
                if (result < 0) {
                    fail(s, "control_invalid");
                    return false;
                }
                if (result == 1)
                    control_line(s, s->control.text);
                if (s->stopping)
                    return false;
            }
        } else if (n == 0) {
            fail(s, "owner_lost");
            return false;
        } else if (errno == EINTR) {
            continue;
        } else if (errno == EAGAIN || errno == EWOULDBLOCK) {
            return true;
        } else {
            fail(s, "owner_lost");
            return false;
        }
    }
    return false;
}

static void read_relay(struct init_state *s)
{
    for (size_t batch = 0; batch < 32; ++batch) {
        char packet[2];
        ssize_t n = recv(s->relay_fd, packet, sizeof(packet), 0);
        if (n == 1 && packet[0] == 'R' && !s->relay_ready) {
            s->relay_ready = true;
            s->relay_heartbeat = now_ms();
        } else if (n == 1 && packet[0] == 'H' && s->relay_ready) {
            int64_t now = now_ms();
            if (now - s->relay_heartbeat >= WATCHDOG_MS) {
                fail(s, "relay_lost");
                return;
            }
            s->relay_heartbeat = now;
        } else if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) {
            return;
        } else if (n < 0 && errno == EINTR) {
            continue;
        } else {
            fail(s, "relay_lost");
            return;
        }
    }
}

static int cleanup(struct init_state *s)
{
    if (s->child_pipe >= 0 && !s->managed) {
        close(s->child_pipe);
        s->child_pipe = -1;
    }
    if (s->relay_fd >= 0) {
        close(s->relay_fd); /* Relay closes every accepted TCP and UDS. */
        s->relay_fd = -1;
    }
    if (!s->isolation_verified)
        return 0; /* Never issue kill(-1) outside our validated private PID ns. */
    /* Only error-free pre-GO cancellation may intentionally abort the probe. */
    if (s->managed && s->stopping && !s->error && !s->authorized &&
        !s->probe_done && s->child > 0 && !s->child_reaped && !s->child_eof)
        s->probe_aborted = true;
    (void)kill(-1, SIGTERM);
    int64_t term_deadline = now_ms() + TERM_MS;
    int64_t reap_deadline = term_deadline + REAP_MS;
    bool forced = false;
    for (;;) {
        int status;
        pid_t pid = 0;
        /* A stream of exiting/forking descendants must not postpone the
         * grace deadline or SIGKILL indefinitely by monopolizing waitpid. */
        for (size_t batch = 0; batch < 128; ++batch) {
            pid = waitpid(-1, &status, WNOHANG);
            if (pid <= 0)
                break;
            if (pid == s->child) {
                s->child_reaped = true;
                s->child_status = status;
                emit_exit(s);
            }
            if (pid == s->relay)
                s->relay = -1;
        }
        int wait_error = errno;
        if (s->managed) {
            const char *old_error = s->error;
            read_child_report(s);
            resolve_launcher(s);
            emit_exit(s);
            if (!old_error && s->error && s->status_valid) {
                char message[64];
                snprintf(message, sizeof(message), "ERROR 1 %s\n", s->error);
                (void)status_message(s->status_fd, message);
            }
        }
        if (pid < 0) {
            if (wait_error == ECHILD)
                return s->relay > 0 ? -1 : 0;
            if (wait_error != EINTR)
                return -1;
        }
        int64_t now = now_ms();
        if (now >= term_deadline) {
            (void)kill(-1, SIGKILL); /* All descendants, including setsid/double-fork. */
            forced = true;
        }
        if (forced && now >= reap_deadline)
            return -1;
        (void)poll(NULL, 0, 50);
    }
}

static int validate_program(struct init_state *s)
{
    struct stat script, shell;
    if (s->managed) {
        if (stat(s->argv[0], &shell) != 0 || !S_ISREG(shell.st_mode) ||
            !(shell.st_mode & 0111) ||
            (shell.st_dev == s->helper_exe.st_dev && shell.st_ino == s->helper_exe.st_ino)) {
            fail(s, "exec_failed");
            return -1;
        }
        return 0;
    }
    if (stat(s->script_path, &script) != 0 || !S_ISREG(script.st_mode)) {
        fail(s, "script_invalid");
        return -1;
    }
    if (stat("/bin/sh", &shell) != 0 || !S_ISREG(shell.st_mode) ||
        !(shell.st_mode & 0111) ||
        (shell.st_dev == s->helper_exe.st_dev && shell.st_ino == s->helper_exe.st_ino)) {
        fail(s, "exec_failed");
        return -1;
    }
    return 0;
}

static int prepare(struct init_state *s, const uint64_t owner[6])
{
    struct stat read_st, write_st;
    if (trusted_signals() != 0) {
        fail(s, "isolation_failed");
        return -1;
    }
    /* Never write diagnostics through an unvalidated, possibly blocking FD. */
    if (check_pipe(s->status_fd, O_WRONLY, &write_st) != 0 || aliases_stdio(&write_st)) {
        fail(s, "control_invalid");
        return -1;
    }
    s->status_valid = true;
    if (check_pipe(s->owner_fd, O_RDONLY, &read_st) != 0 || aliases_stdio(&read_st) ||
        (read_st.st_dev == write_st.st_dev && read_st.st_ino == write_st.st_ino)) {
        fail(s, "control_invalid");
        return -1;
    }
    if (check_namespaces_mode(owner, s->share) != 0) {
        fail(s, "namespace_invalid");
        return -1;
    }
    s->isolation_verified = true;
    if (check_stdio() != 0) {
        fail(s, "stdio_invalid");
        return -1;
    }
    int keep[] = {s->owner_fd, s->status_fd};
    if (close_except(keep, 2, true) != 0 || harden_trusted() != 0 ||
        prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0) {
        fail(s, "isolation_failed");
        return -1;
    }
    if (!s->share && check_loopback() != 0) {
        fail(s, "network_unavailable");
        return -1;
    }
    /* CHECK needs neither a script file nor a shell/library mount. */
    if (stat("/proc/self/exe", &s->helper_exe) != 0) {
        fail(s, "isolation_failed");
        return -1;
    }
    if (!restricted_mode(s)) {
        s->relay_ready = true;
        return 0;
    }
    int pair[2];
    if (socketpair(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, pair) != 0) {
        fail(s, "relay_failed");
        return -1;
    }
    s->relay_child_fd = pair[1];
    pid_t relay = fork();
    if (relay < 0) {
        close(pair[0]);
        close(pair[1]);
        fail(s, "relay_failed");
        return -1;
    }
    if (relay == 0) {
        close(pair[0]);
        _exit(relay_run(pair[1], s->uds_path));
    }
    close(pair[1]);
    s->relay = relay;
    s->relay_fd = pair[0];
    return 0;
}

static int init_run(struct init_state *s, const uint64_t owner[6])
{
    int64_t started = now_ms();
    s->startup_deadline = started + STARTUP_MS;
    s->last_ping = started;
    (void)prepare(s, owner);
    while (!s->stopping) {
        int64_t now = now_ms();
        if (interrupted) {
            fail(s, "helper_interrupted");
            break;
        }
        if (now - s->last_ping >= WATCHDOG_MS) {
            fail(s, "owner_lost");
            break;
        }
        if (!s->exec_proved && now >= s->startup_deadline) {
            fail(s, "startup_timeout");
            break;
        }
        if (restricted_mode(s) && s->relay_ready && now - s->relay_heartbeat >= WATCHDOG_MS) {
            fail(s, "relay_lost");
            break;
        }
        /* Check liveness and corruption before publishing/using the GO gate. */
        bool control_drained = read_control(s);
        if (restricted_mode(s))
            read_relay(s);
        reap_children(s);
        read_child_report(s);
        if (s->stopping)
            break;
        resolve_launcher(s);
        if (s->stopping)
            break;
        if (s->relay_ready && !s->probe_done && s->child < 0 &&
            start_launcher(s, true) != 0)
            fail(s, "launcher_failed");
        if (s->probe_done && !s->ready && !s->stopping) {
            if (status_message(s->status_fd, "READY 1\n") != 0)
                fail(s, "status_blocked");
            else
                s->ready = true;
        }
        now = now_ms();
        if (interrupted)
            fail(s, "helper_interrupted");
        if (now - s->last_ping >= WATCHDOG_MS)
            fail(s, "owner_lost");
        if (restricted_mode(s) && s->relay_ready && now - s->relay_heartbeat >= WATCHDOG_MS)
            fail(s, "relay_lost");
        if (!s->exec_proved && now >= s->startup_deadline)
            fail(s, "startup_timeout");
        if (!s->stopping && control_drained && s->authorized && s->check && s->control.used == 0)
            s->stopping = true;
        if (!s->stopping && control_drained && s->authorized && !s->check && s->child < 0 &&
            s->control.used == 0 && validate_program(s) == 0 &&
            start_launcher(s, false) != 0)
            fail(s, "launcher_failed");
        if (s->exec_proved && s->child_reaped) {
            emit_exit(s);
            s->stopping = true;
        }
        if (s->stopping)
            break;
        struct pollfd fds[] = {
            {s->owner_fd, POLLIN, 0}, {s->relay_fd, POLLIN, 0},
            {s->child_pipe, POLLIN, 0}
        };
        int n = poll(fds, 3, 100);
        if (n < 0 && errno != EINTR)
            fail(s, "control_failed");
    }
    if (s->managed && s->status_valid &&
        (!s->authorized || (s->probe_done && s->child < 0)))
        (void)status_message(s->status_fd, "NOTSTARTED 1\n");
    if (s->error && s->status_valid) {
        char message[64];
        snprintf(message, sizeof(message), "ERROR 1 %s\n", s->error);
        (void)status_message(s->status_fd, message);
    }
    if (cleanup(s) != 0) {
        if (s->status_valid)
            (void)status_message(s->status_fd, "ERROR 1 cleanup_incomplete\n");
        return FAILURE_EXIT;
    }
    if (interrupted && !s->error) {
        fail(s, "helper_interrupted");
        if (s->status_valid)
            (void)status_message(s->status_fd, "ERROR 1 helper_interrupted\n");
    }
    if (s->child_pipe >= 0)
        close(s->child_pipe);
    if ((s->error && !s->managed) || !s->isolation_verified)
        return FAILURE_EXIT;
    if (status_message(s->status_fd, "CLEAN 1\n") != 0)
        return FAILURE_EXIT;
    return 0;
}

/* Sealed owner memfd: magic, then NUL-terminated fields (cwd, argv, env).
 * Parsing happens only in trusted init; the FD is closed before any fork.
 * JSON and user environment never enter the trusted component environment. */
static int read_workload(struct init_state *s, int fd)
{
    struct stat st;
    int seals = fcntl(fd, F_GET_SEALS);
    int required = F_SEAL_SEAL | F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_WRITE;
    if (fd <= 2 || fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) ||
        st.st_size < 16 || st.st_size > 524288 || seals < 0 || (seals & required) != required)
        return -1;
    size_t size = (size_t)st.st_size;
    char *data = malloc(size + 1);
    if (!data)
        return -1;
    size_t used = 0;
    while (used < size) {
        ssize_t n = pread(fd, data + used, size - used, (off_t)used);
        if (n > 0)
            used += (size_t)n;
        else if (n < 0 && errno == EINTR)
            continue;
        else {
            free(data);
            return -1;
        }
    }
    close(fd);
    data[size] = 0;
    if (memcmp(data, "CFMW0001", 8) != 0) {
        free(data);
        return -1;
    }
    uint32_t argc, envc;
    memcpy(&argc, data + 8, 4);
    memcpy(&envc, data + 12, 4);
    if (!argc || argc > 256 || envc > 96) {
        free(data);
        return -1;
    }
    s->workload_data = data;
    s->argv = calloc((size_t)argc + 1, sizeof(char *));
    s->env = calloc((size_t)envc + 1, sizeof(char *));
    if (!s->argv || !s->env)
        return -1;
    size_t offset = 16;
    for (uint32_t i = 0; i < 1 + argc + envc; ++i) {
        if (offset >= size)
            return -1;
        char *value = data + offset;
        char *end = memchr(value, 0, size - offset);
        if (!end)
            return -1;
        if (i == 0)
            s->cwd = value;
        else if (i <= argc)
            s->argv[i - 1] = value;
        else {
            if (!strchr(value, '='))
                return -1;
            s->env[i - 1 - argc] = value;
        }
        offset = (size_t)(end - data) + 1;
    }
    return offset == size && s->cwd[0] == '/' && s->argv[0][0] == '/' ? 0 : -1;
}

int main(int argc, char **argv)
{
    if (argc == 2 && strcmp(argv[1], "--version") == 0) {
        static const char version[] = "confine-helper 1\n";
        return write(STDOUT_FILENO, version, sizeof(version) - 1) ==
               (ssize_t)(sizeof(version) - 1) ? 0 : FAILURE_EXIT;
    }
    if (argc == 13 && strcmp(argv[1], "managed-init") == 0) {
        struct init_state s;
        memset(&s, 0, sizeof(s));
        s.managed = true;
        s.share = strcmp(argv[2], "share") == 0;
        bool restricted = strcmp(argv[2], "restricted") == 0;
        uint64_t owner[6], read_fd, write_fd, workload_fd;
        if ((!s.share && !restricted && strcmp(argv[2], "unshare") != 0) ||
            parse_u64(argv[3], &read_fd) != 0 || read_fd != 4 ||
            parse_u64(argv[4], &write_fd) != 0 || write_fd != 5 ||
            parse_u64(argv[5], &workload_fd) != 0 || workload_fd != 6)
            return FAILURE_EXIT;
        for (size_t i = 0; i < 6; ++i)
            if (parse_u64(argv[i + 7], &owner[i]) != 0 || !owner[i])
                return FAILURE_EXIT;
        if (restricted && !valid_path(argv[6], sizeof(((struct sockaddr_un *)0)->sun_path)))
            return FAILURE_EXIT;
        s.owner_fd = (int)read_fd;
        s.status_fd = (int)write_fd;
        s.uds_path = restricted ? argv[6] : NULL;
        s.relay_fd = s.relay_child_fd = s.child_pipe = -1;
        s.relay = s.child = -1;
        if (read_workload(&s, (int)workload_fd) != 0 ||
            dup2(7, STDOUT_FILENO) != STDOUT_FILENO ||
            dup2(8, STDERR_FILENO) != STDERR_FILENO)
            return FAILURE_EXIT;
        close(7);
        close(8);
        int result = init_run(&s, owner);
        free(s.argv);
        free(s.env);
        free(s.workload_data);
        return result;
    }
    if (argc != 12 || strcmp(argv[1], "init") != 0)
        return FAILURE_EXIT;
    uint64_t owner[6], read_fd, write_fd;
    if (parse_u64(argv[2], &read_fd) != 0 || read_fd <= 2 || read_fd > INT_MAX ||
        parse_u64(argv[3], &write_fd) != 0 || write_fd <= 2 || write_fd > INT_MAX ||
        read_fd == write_fd ||
        !valid_path(argv[4], sizeof(((struct sockaddr_un *)0)->sun_path)) ||
        !valid_path(argv[11], PATH_MAX))
        return FAILURE_EXIT;
    for (size_t i = 0; i < 6; ++i)
        if (parse_u64(argv[i + 5], &owner[i]) != 0 || !owner[i])
            return FAILURE_EXIT;
    struct init_state s;
    memset(&s, 0, sizeof(s));
    s.owner_fd = (int)read_fd;
    s.status_fd = (int)write_fd;
    s.uds_path = argv[4];
    s.script_path = argv[11];
    s.relay_fd = s.relay_child_fd = s.child_pipe = -1;
    s.relay = s.child = -1;
    return init_run(&s, owner);
}
