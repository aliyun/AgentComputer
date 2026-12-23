/* Local tests only: include the production translation unit without adding
 * any production bypass, environment switch, or alternate launch mode.
 * These tests are not namespace/bwrap security acceptance tests.
 */
#define _GNU_SOURCE
#include <signal.h>
#include <sys/wait.h>
#include <sys/ptrace.h>
#include <linux/ptrace.h>

static int test_kill(pid_t pid, int sig);
static pid_t test_waitpid(pid_t pid, int *status, int options);

#undef NDEBUG
#define main helper_main
#define kill test_kill
#define waitpid test_waitpid
#include "confine-helper.c"
#undef main
#undef kill
#undef waitpid
#include <assert.h>

static struct init_state *cleanup_test_state;
static int cleanup_test_report_fd, cleanup_test_status;
static bool cleanup_test_aborted, cleanup_test_reaped;
static unsigned int cleanup_test_signals;

static int test_kill(pid_t pid, int sig)
{
    if (!cleanup_test_state) {
        assert(pid != -1);
        return kill(pid, sig);
    }
    assert(pid == -1 && sig == SIGTERM && cleanup_test_signals++ == 0);
    assert(cleanup_test_state->probe_aborted == cleanup_test_aborted);
    if (cleanup_test_report_fd >= 0)
        assert(close(cleanup_test_report_fd) == 0);
    return 0;
}

static pid_t test_waitpid(pid_t pid, int *status, int options)
{
    if (!cleanup_test_state)
        return waitpid(pid, status, options);
    assert(pid == -1 && options == WNOHANG && cleanup_test_signals == 1);
    if (!cleanup_test_reaped) {
        cleanup_test_reaped = true;
        *status = cleanup_test_status;
        return cleanup_test_state->child;
    }
    errno = ECHILD;
    return -1;
}

static void controlled_cleanup(struct init_state *s, int report_fd, int status,
                               bool aborted)
{
    assert(!cleanup_test_state);
    cleanup_test_state = s;
    cleanup_test_report_fd = report_fd;
    cleanup_test_status = status;
    cleanup_test_aborted = aborted;
    cleanup_test_reaped = s->child_reaped;
    cleanup_test_signals = 0;
    assert(cleanup(s) == 0);
    assert(cleanup_test_signals == 1);
    cleanup_test_state = NULL;
}

static uint32_t evaluate(const struct sock_filter *code, size_t length,
                         const struct seccomp_data *data)
{
    uint32_t a = 0;
    for (size_t pc = 0; pc < length; ++pc) {
        const struct sock_filter *i = &code[pc];
        switch (i->code) {
        case BPF_LD | BPF_W | BPF_ABS:
            assert(i->k <= sizeof(*data) - sizeof(a));
            memcpy(&a, (const unsigned char *)data + i->k, sizeof(a));
            break;
        case BPF_ALU | BPF_AND | BPF_K:
            a &= i->k;
            break;
        case BPF_JMP | BPF_JEQ | BPF_K:
            pc += (a == i->k) ? i->jt : i->jf;
            break;
        case BPF_JMP | BPF_JGE | BPF_K:
            pc += (a >= i->k) ? i->jt : i->jf;
            break;
        case BPF_JMP | BPF_JGT | BPF_K:
            pc += (a > i->k) ? i->jt : i->jf;
            break;
        case BPF_JMP | BPF_JSET | BPF_K:
            pc += (a & i->k) ? i->jt : i->jf;
            break;
        case BPF_RET | BPF_K:
            return i->k;
        default:
            assert(!"unexpected BPF instruction");
        }
    }
    assert(!"BPF fell off program");
    return 0;
}

static uint32_t filter_result(int nr, uint64_t a0, uint64_t a1, uint64_t a2)
{
    struct sock_filter code[FILTER_MAX];
    struct seccomp_data data;
    memset(&data, 0, sizeof(data));
    data.arch = NATIVE_ARCH;
    data.nr = nr;
    data.args[0] = a0;
    data.args[1] = a1;
    data.args[2] = a2;
    size_t length = build_workload_filter(code, FILTER_MAX, 2);
    assert(length && length <= FILTER_MAX);
    return evaluate(code, length, &data);
}

static void test_filter(void)
{
    struct sock_filter code[FILTER_MAX];
    struct seccomp_data data;
    memset(&data, 0, sizeof(data));
    data.arch = NATIVE_ARCH ^ 1;
    data.nr = SYS_socket;
    size_t length = build_workload_filter(code, FILTER_MAX, 2);
    assert(evaluate(code, length, &data) == SECCOMP_RET_KILL_PROCESS);
    assert(build_workload_filter(code, 4, 2) == 0);
    assert(filter_result(0x40000000, 0, 0, 0) == SECCOMP_RET_KILL_PROCESS);
    assert(filter_result(-1, 0, 0, 0) == SECCOMP_RET_KILL_PROCESS);
    const int domains[] = {AF_INET, AF_INET6};
    for (size_t d = 0; d < 2; ++d)
        for (int bits = 0; bits < 4; ++bits)
            for (int proto = 0; proto < 2; ++proto) {
                int type = SOCK_STREAM | ((bits & 1) ? SOCK_NONBLOCK : 0) |
                           ((bits & 2) ? SOCK_CLOEXEC : 0);
                assert(filter_result(SYS_socket, domains[d], type, proto ? IPPROTO_TCP : 0)
                       == SECCOMP_RET_ALLOW);
            }
    const int denied_domains[] = {AF_UNIX, AF_PACKET, AF_VSOCK, AF_NETLINK, AF_UNSPEC};
    for (size_t d = 0; d < sizeof(denied_domains) / sizeof(denied_domains[0]); ++d)
        assert(filter_result(SYS_socket, denied_domains[d], SOCK_STREAM, 0) == RET_DENY);
    for (int type = 0; type < 256; ++type) {
        uint32_t expected = type == SOCK_STREAM ? SECCOMP_RET_ALLOW : RET_DENY;
        assert(filter_result(SYS_socket, AF_INET, type, 0) == expected);
        assert(filter_result(SYS_socket, AF_INET6, type | SOCK_CLOEXEC | SOCK_NONBLOCK, 0)
               == expected);
    }
    assert(filter_result(SYS_socket, AF_INET, SOCK_STREAM | 0x10000000, 0) == RET_DENY);
    assert(filter_result(SYS_socket, AF_INET, SOCK_STREAM, IPPROTO_UDP) == RET_DENY);
    assert(filter_result(SYS_socket, AF_INET, SOCK_RAW, IPPROTO_TCP) == RET_DENY);
    assert(filter_result(SYS_socket, (UINT64_C(1) << 32) | AF_INET, SOCK_STREAM, 0) == RET_DENY);
    assert(filter_result(SYS_socket, AF_INET, (UINT64_C(1) << 32) | SOCK_STREAM, 0) == RET_DENY);
    assert(filter_result(SYS_socket, AF_INET, SOCK_STREAM, UINT64_C(1) << 32) == RET_DENY);
    assert(filter_result(SYS_socketpair, AF_UNIX, SOCK_STREAM, 0) == RET_DENY);
    const int denied[] = {
        SYS_pidfd_getfd, SYS_pidfd_send_signal, SYS_unshare, SYS_setns,
        SYS_ptrace, SYS_process_vm_readv, SYS_process_vm_writev, SYS_kcmp,
        SYS_io_uring_setup, SYS_io_uring_enter, SYS_io_uring_register,
        SYS_mount, SYS_umount2, SYS_mount_setattr, SYS_bpf, SYS_reboot
    };
    for (size_t i = 0; i < sizeof(denied) / sizeof(denied[0]); ++i)
        assert(filter_result(denied[i], 0, 0, 0) == RET_DENY);
    assert(filter_result(SYS_clone3, 0, 0, 0) == RET_NOSYS);
    assert(filter_result(SYS_clone, SIGCHLD, 0, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_clone, UINT32_C(0x00010f00), 0, 0) == SECCOMP_RET_ALLOW);
    for (unsigned int bit = 0; bit < 32; ++bit)
        if ((UINT32_C(1) << bit) & NEW_NAMESPACE_FLAGS)
            assert(filter_result(SYS_clone, (UINT32_C(1) << bit) | SIGCHLD, 0, 0) == RET_DENY);
    assert(filter_result(SYS_clone, UINT64_C(1) << 32, 0, 0) == RET_DENY);
    const int signals[] = {SYS_kill, SYS_tkill, SYS_tgkill,
                           SYS_rt_sigqueueinfo, SYS_rt_tgsigqueueinfo};
    for (size_t i = 0; i < sizeof(signals) / sizeof(signals[0]); ++i) {
        assert(filter_result(signals[i], 0, 0, 0) == RET_DENY);
        assert(filter_result(signals[i], 1, 0, 0) == RET_DENY);
        assert(filter_result(signals[i], 2, 0, 0) == RET_DENY);
        assert(filter_result(signals[i], UINT64_MAX, 0, 0) == RET_DENY);
        assert(filter_result(signals[i], UINT32_MAX, 0, 0) == RET_DENY);
        assert(filter_result(signals[i], 3, 0, 0) == SECCOMP_RET_ALLOW);
    }
    const int mutations[] = {SYS_sched_setparam, SYS_sched_setscheduler,
                              SYS_sched_setattr, SYS_sched_setaffinity, SYS_prlimit64};
    for (size_t i = 0; i < sizeof(mutations) / sizeof(mutations[0]); ++i) {
        assert(filter_result(mutations[i], 0, 0, 0) == SECCOMP_RET_ALLOW);
        assert(filter_result(mutations[i], 1, 0, 0) == RET_DENY);
        assert(filter_result(mutations[i], 2, 0, 0) == RET_DENY);
        assert(filter_result(mutations[i], 3, 0, 0) == SECCOMP_RET_ALLOW);
        assert(filter_result(mutations[i], UINT32_MAX, 0, 0) == RET_DENY);
    }
    assert(filter_result(SYS_setpriority, 0, 0, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_setpriority, 0, 1, 0) == RET_DENY);
    assert(filter_result(SYS_setpriority, 0, 2, 0) == RET_DENY);
    assert(filter_result(SYS_setpriority, 0, 3, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_setpriority, 1, 0, 0) == RET_DENY);
    assert(filter_result(SYS_setpriority, 2, 0, 0) == RET_DENY);
    assert(filter_result(SYS_ioprio_set, 1, 0, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_ioprio_set, 1, 1, 0) == RET_DENY);
    assert(filter_result(SYS_ioprio_set, 2, 0, 0) == RET_DENY);
    assert(filter_result(SYS_ioctl, 0, 0x5412, 0) == RET_DENY);
    assert(filter_result(SYS_ioctl, 0, 0x541c, 0) == RET_DENY);
    assert(filter_result(SYS_ioctl, 0, 0x5401, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_execve, 0, 0, 0) == SECCOMP_RET_ALLOW);
    assert(filter_result(SYS_read, 0, 0, 0) == SECCOMP_RET_ALLOW);
}

static void test_parsing(void)
{
    uint64_t value;
    assert(parse_u64("18446744073709551615", &value) == 0 && value == UINT64_MAX);
    const char *const invalid[] = {"", "-1", "+1", "1 ", " 1", "0x10", "1\n",
                                   "18446744073709551616", "999999999999999999999999"};
    for (size_t i = 0; i < sizeof(invalid) / sizeof(invalid[0]); ++i)
        assert(parse_u64(invalid[i], &value) == -1);
    assert(valid_path("/run/proxy.sock", 108));
    assert(valid_path("/workspace/\xc3\xa9.sh", PATH_MAX));
    assert(!valid_path("relative", 108));
    assert(!valid_path("/bad\npath", 108));
    char path[109];
    memset(path, 'x', sizeof(path));
    path[0] = '/';
    path[108] = 0;
    assert(!valid_path(path, 108));
    struct line_reader line = {{0}, 0};
    const char *text = "GO 1\nPING 1\n";
    int completed = 0;
    for (size_t i = 0; text[i]; ++i) {
        int n = line_byte(&line, (unsigned char)text[i]);
        assert(n >= 0);
        if (n == 1) {
            assert(strcmp(line.text, completed ? "PING 1" : "GO 1") == 0);
            ++completed;
        }
    }
    assert(completed == 2 && line.used == 0);
    assert(line_byte(&line, '\n') == -1);
    assert(line_byte(&line, '\r') == -1);
    assert(line_byte(&line, 0) == -1);
    assert(line_byte(&line, 0x80) == -1);
    for (size_t i = 0; i < LINE_SIZE - 1; ++i)
        assert(line_byte(&line, 'a') == 0);
    assert(line_byte(&line, 'a') == -1);
}

static struct init_state fake_init(int status_fd)
{
    struct init_state state;
    memset(&state, 0, sizeof(state));
    state.status_fd = status_fd;
    state.status_valid = true;
    state.child = state.child_pipe = state.relay_fd = -1;
    state.relay = 2;
    state.last_ping = now_ms();
    return state;
}

static void test_control(void)
{
    int output[2];
    assert(pipe2(output, O_CLOEXEC | O_NONBLOCK) == 0);
    struct init_state s = fake_init(output[1]);
    control_line(&s, "GO 1");
    assert(s.stopping && !s.authorized && strcmp(s.error, "control_invalid") == 0);
    s = fake_init(output[1]);
    s.ready = s.probe_done = true;
    control_line(&s, "GO 1");
    assert(s.authorized && !s.stopping && s.child == -1); /* No fork in parser. */
    control_line(&s, "GO 1");
    assert(s.stopping && strcmp(s.error, "control_invalid") == 0);
    s = fake_init(output[1]);
    s.ready = true;
    control_line(&s, "CHECK 1");
    assert(s.check && !s.stopping && s.child == -1 && !s.exec_proved);
    control_line(&s, "STOP 1");
    assert(s.stopping && strcmp(s.error, "owner_lost") == 0);
    s = fake_init(output[1]);
    control_line(&s, "STOP 1");
    assert(s.stopping && !s.authorized && strcmp(s.error, "owner_lost") == 0);
    s = fake_init(output[1]);
    s.last_ping = now_ms() - 1000;
    control_line(&s, "PING 1");
    assert(s.last_ping > 0 && !s.stopping);
    char pong[16];
    ssize_t n = read(output[0], pong, sizeof(pong));
    assert(n == 7 && memcmp(pong, "PONG 1\n", 7) == 0);
    s = fake_init(output[1]);
    s.ready = true;
    s.last_ping = now_ms() - WATCHDOG_MS - 1;
    control_line(&s, "PING 1");
    assert(s.stopping && strcmp(s.error, "owner_lost") == 0);
    control_line(&s, "GO 1");
    assert(!s.authorized && s.child == -1); /* Late owner cannot reopen the gate. */
    const char *const invalid[] = {"GO 2", "GO 1 ", "go 1", "READY 1", "PONG 1", "UNKNOWN 1"};
    for (size_t i = 0; i < sizeof(invalid) / sizeof(invalid[0]); ++i) {
        s = fake_init(output[1]);
        s.ready = true;
        control_line(&s, invalid[i]);
        assert(s.stopping && strcmp(s.error, "control_invalid") == 0);
    }
    const char *const queued[] = {"GO 1\nBROKEN 1\n", "GO 1\nGO 1\n", "GO 1\n",
                                 "CHECK 1\nBAD 1\n", "CHECK 1\nSTOP 1\nBAD 1\n",
                                 "STOP 1\nCHECK 1\n"};
    const char *const errors[] = {"control_invalid", "control_invalid", "owner_lost",
                                 "control_invalid", "owner_lost", "owner_lost"};
    for (size_t i = 0; i < sizeof(queued) / sizeof(queued[0]); ++i) {
        int input[2];
        assert(pipe2(input, O_CLOEXEC | O_NONBLOCK) == 0);
        s = fake_init(output[1]);
        s.owner_fd = input[0];
        s.ready = s.probe_done = true;
        assert(write(input[1], queued[i], strlen(queued[i])) == (ssize_t)strlen(queued[i]));
        close(input[1]);
        read_control(&s);
        assert(s.stopping && s.child == -1 && !s.exec_proved);
        assert(strcmp(s.error, errors[i]) == 0);
        close(input[0]);
    }
    close(output[0]);
    close(output[1]);
}

static void test_exec_protocol(void)
{
    int output[2];
    assert(pipe2(output, O_CLOEXEC | O_NONBLOCK) == 0);
    struct init_state s = fake_init(output[1]);
    s.child_eof = s.child_reaped = true;
    s.child_report_length = 1;
    s.child_report[0] = 'P';
    s.child_status = 0;
    resolve_launcher(&s);
    assert(s.probe_done && !s.child_eof && s.child == -1);
    resolve_launcher(&s);
    assert(!s.error && !s.exec_proved); /* CHECK/pre-GO must not become exec. */
    const int exit_codes[] = {0, 1, 124, 125, 255};
    for (size_t i = 0; i < sizeof(exit_codes) / sizeof(exit_codes[0]); ++i) {
        s = fake_init(output[1]);
        s.probe_done = s.authorized = s.child_eof = s.child_reaped = true;
        s.child = 123;
        s.child_status = exit_codes[i] << 8;
        s.child_report_length = 1;
        s.child_report[0] = 'R';
        resolve_launcher(&s);
        assert(s.exec_proved && !s.error);
        emit_exit(&s);
        char got[64], expected[64];
        ssize_t n = read(output[0], got, sizeof(got));
        int length = snprintf(expected, sizeof(expected), "EXEC 1\nEXIT 1 %d\n", exit_codes[i]);
        assert(n == length && memcmp(got, expected, (size_t)n) == 0);
    }
    /* SIGKILL after the prepared byte must NEVER be interpreted as exec. */
    s = fake_init(output[1]);
    s.probe_done = s.authorized = s.child_eof = s.child_reaped = true;
    s.child = 123;
    s.child_status = SIGKILL;
    s.child_report_length = 1;
    s.child_report[0] = 'R';
    resolve_launcher(&s);
    assert(!s.exec_proved && strcmp(s.error, "exec_uncertain") == 0);
    for (size_t length = 0; length <= 7; ++length) {
        if (length == 1)
            continue;
        s = fake_init(output[1]);
        s.probe_done = s.authorized = s.child_eof = s.child_reaped = true;
        s.child = 123;
        s.child_report_length = length;
        memset(s.child_report, 'x', sizeof(s.child_report));
        s.child_report[0] = 'R';
        resolve_launcher(&s);
        assert(!s.exec_proved && strcmp(s.error, "exec_uncertain") == 0);
    }
    s = fake_init(output[1]);
    s.probe_done = s.authorized = s.child_eof = s.child_reaped = true;
    s.child = 123;
    s.child_report_length = 6;
    s.child_report[0] = 'R';
    s.child_report[1] = 'E';
    resolve_launcher(&s);
    assert(!s.exec_proved && strcmp(s.error, "exec_failed") == 0);
    close(output[0]);
    close(output[1]);
}

struct real_exec_fixture {
    struct init_state s;
    int output[2];
};

static struct real_exec_fixture real_exec_start(const char *path, const char *script,
                                               bool traced)
{
    assert(!cleanup_test_state);
    assert(alarm(10) == 0);
    struct real_exec_fixture f;
    int report[2];
    assert(pipe2(f.output, O_CLOEXEC | O_NONBLOCK) == 0);
    assert(pipe2(report, O_CLOEXEC) == 0);
    assert(set_fd_flags(report[0], true) == 0);
    f.s = fake_init(f.output[1]);
    f.s.probe_done = f.s.authorized = true;
    assert(stat("/proc/self/exe", &f.s.helper_exe) == 0);
    pid_t owner = getpid();
    f.s.child = fork();
    assert(f.s.child >= 0);
    if (f.s.child == 0) {
        assert(prctl(PR_SET_PDEATHSIG, SIGKILL, 0, 0, 0) == 0);
        assert(getppid() == owner);
        assert(close(f.output[0]) == 0);
        assert(close(f.output[1]) == 0);
        assert(close(report[0]) == 0);
        int flags = fcntl(report[1], F_GETFD);
        assert(flags >= 0 && (flags & FD_CLOEXEC) != 0);
        assert(write(report[1], "R", 1) == 1);
        if (traced) {
            assert(ptrace(PTRACE_TRACEME, 0, NULL, NULL) == 0);
            assert(raise(SIGSTOP) == 0);
        }
        char *const args[] = {(char *)"sh", (char *)"-c", (char *)script, NULL};
        execve(path, args, environ);
        child_report_error(report[1], errno);
    }
    assert(close(report[1]) == 0);
    f.s.child_pipe = report[0];
    return f;
}

static int real_exec_wait(struct real_exec_fixture *f, int options)
{
    assert(f->s.child > 0 && !f->s.child_reaped);
    int status;
    pid_t pid;
    do {
        pid = waitpid(f->s.child, &status, options);
    } while (pid < 0 && errno == EINTR);
    assert(pid == f->s.child);
    return status;
}

static void real_exec_reap(struct real_exec_fixture *f)
{
    f->s.child_status = real_exec_wait(f, 0);
    assert(WIFEXITED(f->s.child_status) || WIFSIGNALED(f->s.child_status));
    f->s.child_reaped = true;
}

static void real_exec_report(struct real_exec_fixture *f)
{
    int64_t deadline = now_ms() + 5000;
    while (!f->s.child_eof) {
        int64_t remaining = deadline - now_ms();
        assert(remaining > 0);
        struct pollfd p = {.fd = f->s.child_pipe, .events = POLLIN};
        int n = poll(&p, 1, (int)remaining);
        if (n < 0 && errno == EINTR)
            continue;
        assert(n == 1 && (p.revents & (POLLIN | POLLHUP)) != 0);
        read_child_report(&f->s);
        assert(!f->s.error);
    }
    assert(f->s.child_pipe == -1);
}

static void real_exec_output(struct real_exec_fixture *f, const char *expected)
{
    char got[64];
    if (*expected) {
        ssize_t n = read(f->output[0], got, sizeof(got));
        assert(n == (ssize_t)strlen(expected) && memcmp(got, expected, (size_t)n) == 0);
    }
    assert(read(f->output[0], got, sizeof(got)) == -1 &&
           (errno == EAGAIN || errno == EWOULDBLOCK));
}

static void real_exec_close(struct real_exec_fixture *f)
{
    assert(f->s.child_reaped && f->s.child_eof && f->s.child_pipe == -1);
    assert(close(f->output[0]) == 0);
    assert(close(f->output[1]) == 0);
    (void)alarm(0);
}

static void test_real_exec_fast_exit(void)
{
    const int codes[] = {0, 124, 125};
    for (size_t i = 0; i < sizeof(codes) / sizeof(codes[0]); ++i) {
        char script[32], expected[64];
        snprintf(script, sizeof(script), "exit %d", codes[i]);
        struct real_exec_fixture f = real_exec_start("/bin/sh", script, false);
        real_exec_reap(&f);
        assert(WIFEXITED(f.s.child_status) && WEXITSTATUS(f.s.child_status) == codes[i]);
        real_exec_report(&f);
        assert(f.s.child_report_length == 1 && f.s.child_report[0] == 'R');
        resolve_launcher(&f.s);
        assert(f.s.exec_proved && !f.s.error && !f.s.stopping);
        emit_exit(&f.s);
        assert(f.s.exit_sent);
        resolve_launcher(&f.s);
        emit_exit(&f.s);
        snprintf(expected, sizeof(expected), "EXEC 1\nEXIT 1 %d\n", codes[i]);
        real_exec_output(&f, expected);
        real_exec_close(&f);
    }
}

static void test_real_exec_live_exe(void)
{
    struct real_exec_fixture f = real_exec_start("/bin/sh", "kill -STOP \"$$\"; exit 0", false);
    int status = real_exec_wait(&f, WUNTRACED);
    assert(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP);
    real_exec_report(&f);
    assert(f.s.child_report_length == 1 && f.s.child_report[0] == 'R');
    char path[64];
    struct stat st;
    snprintf(path, sizeof(path), "/proc/%ld/exe", (long)f.s.child);
    assert(stat(path, &st) == 0);
    assert(st.st_dev != f.s.helper_exe.st_dev || st.st_ino != f.s.helper_exe.st_ino);
    resolve_launcher(&f.s);
    assert(f.s.exec_proved && !f.s.child_reaped && !f.s.error);
    emit_exit(&f.s);
    assert(!f.s.exit_sent);
    real_exec_output(&f, "EXEC 1\n");
    assert(kill(f.s.child, SIGCONT) == 0);
    real_exec_reap(&f);
    assert(WIFEXITED(f.s.child_status) && WEXITSTATUS(f.s.child_status) == 0);
    resolve_launcher(&f.s);
    emit_exit(&f.s);
    assert(f.s.exit_sent && !f.s.error);
    real_exec_output(&f, "EXIT 1 0\n");
    real_exec_close(&f);
}

static void test_real_exec_enoent(void)
{
    /* An empty path guarantees ENOENT without filesystem setup or collisions. */
    struct real_exec_fixture f = real_exec_start("", "exit 0", false);
    real_exec_reap(&f);
    assert(WIFEXITED(f.s.child_status) && WEXITSTATUS(f.s.child_status) == FAILURE_EXIT);
    real_exec_report(&f);
    assert(f.s.child_report_length == 6 && f.s.child_report[0] == 'R' &&
           f.s.child_report[1] == 'E');
    uint32_t error;
    memcpy(&error, f.s.child_report + 2, sizeof(error));
    assert(error == ENOENT);
    resolve_launcher(&f.s);
    assert(!f.s.exec_proved && f.s.stopping && f.s.error &&
           strcmp(f.s.error, "exec_failed") == 0);
    emit_exit(&f.s);
    assert(!f.s.exit_sent);
    real_exec_output(&f, "");
    real_exec_close(&f);
}

static void test_real_exec_entry_kill(void)
{
    struct real_exec_fixture f = real_exec_start("/bin/sh", "exit 0", true);
    int status = real_exec_wait(&f, 0);
    assert(WIFSTOPPED(status) && WSTOPSIG(status) == SIGSTOP);
    assert(ptrace(PTRACE_SETOPTIONS, f.s.child, NULL,
                  (void *)(uintptr_t)(PTRACE_O_TRACESYSGOOD | PTRACE_O_EXITKILL)) == 0);
    bool exec_entry = false;
    for (size_t stops = 0; stops < 128; ++stops) {
        assert(ptrace(PTRACE_SYSCALL, f.s.child, NULL, NULL) == 0);
        status = real_exec_wait(&f, 0);
        assert(WIFSTOPPED(status) && WSTOPSIG(status) == (SIGTRAP | 0x80));
        struct ptrace_syscall_info info;
        memset(&info, 0, sizeof(info));
        long length = ptrace(PTRACE_GET_SYSCALL_INFO, f.s.child,
                             (void *)(uintptr_t)sizeof(info), &info);
        assert(length >= (long)offsetof(struct ptrace_syscall_info, entry));
        assert(info.arch == NATIVE_ARCH);
        if (info.op == PTRACE_SYSCALL_INFO_ENTRY) {
            assert(length >= (long)(offsetof(struct ptrace_syscall_info, entry) +
                                    sizeof(info.entry)));
            if (info.entry.nr == SYS_execve) {
                exec_entry = true;
                break;
            }
        } else {
            assert(info.op == PTRACE_SYSCALL_INFO_EXIT);
        }
    }
    assert(exec_entry);
    read_child_report(&f.s);
    assert(!f.s.child_eof && f.s.child_report_length == 1 && f.s.child_report[0] == 'R');
    char path[64];
    struct stat st;
    snprintf(path, sizeof(path), "/proc/%ld/exe", (long)f.s.child);
    assert(stat(path, &st) == 0);
    assert(st.st_dev == f.s.helper_exe.st_dev && st.st_ino == f.s.helper_exe.st_ino);
    resolve_launcher(&f.s);
    emit_exit(&f.s);
    assert(!f.s.exec_proved && !f.s.exit_sent && !f.s.error);
    real_exec_output(&f, "");
    assert(kill(f.s.child, SIGKILL) == 0);
    real_exec_reap(&f);
    assert(WIFSIGNALED(f.s.child_status) && WTERMSIG(f.s.child_status) == SIGKILL);
    real_exec_report(&f);
    assert(f.s.child_report_length == 1 && f.s.child_report[0] == 'R');
    resolve_launcher(&f.s);
    assert(!f.s.exec_proved && f.s.stopping && f.s.error &&
           strcmp(f.s.error, "exec_uncertain") == 0);
    emit_exit(&f.s);
    assert(!f.s.exit_sent);
    real_exec_output(&f, "");
    real_exec_close(&f);
}

static void test_managed_probe_cancellation(void)
{
    static const struct {
        const char *report;
        size_t length;
        int status;
        bool stop, reaped, eof, aborted;
        const char *prior_error, *error;
    } cases[] = {
        {"", 0, SIGTERM, true, false, false, true, NULL, NULL},
        {"P", 1, SIGTERM, true, false, false, true, NULL, NULL},
        {"", 0, SIGKILL, true, false, false, true, NULL, NULL},
        {"E\1\0\0\0", 5, FAILURE_EXIT << 8, true, false, false, true, NULL, "workload_probe_failed"},
        {"E\1\0\0\0", 5, SIGTERM, true, false, false, true, NULL, "workload_probe_failed"},
        {"E", 1, SIGTERM, true, false, false, true, NULL, "workload_probe_failed"},
        {"R", 1, SIGTERM, true, false, false, true, NULL, "workload_probe_failed"},
        {"", 0, FAILURE_EXIT << 8, true, false, false, true, NULL, "workload_probe_failed"},
        {"", 0, SIGSEGV, true, false, false, true, NULL, "workload_probe_failed"},
        {"", 0, SIGTERM, false, false, false, false, NULL, "workload_probe_failed"},
        {"", 0, SIGTERM, true, false, false, false, "relay_lost", "relay_lost"},
        {"", 0, SIGTERM, true, true, false, false, NULL, "workload_probe_failed"},
        {"", 0, SIGTERM, true, false, true, false, NULL, "workload_probe_failed"},
    };
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); ++i) {
        int output[2], report[2];
        assert(pipe2(output, O_CLOEXEC | O_NONBLOCK) == 0);
        assert(pipe2(report, O_CLOEXEC | O_NONBLOCK) == 0);
        struct init_state s = fake_init(output[1]);
        s.managed = s.isolation_verified = true;
        s.relay = -1;
        s.child = 123;
        s.child_pipe = report[0];
        s.child_reaped = cases[i].reaped;
        s.child_status = cases[i].status;
        assert(write(report[1], cases[i].report, cases[i].length) == (ssize_t)cases[i].length);
        if (cases[i].eof) {
            assert(close(report[1]) == 0);
            report[1] = -1;
        }
        read_child_report(&s);
        assert(s.child_eof == cases[i].eof && !s.probe_done && !s.probe_aborted && !s.error);
        if (cases[i].prior_error)
            fail(&s, cases[i].prior_error);
        if (cases[i].stop)
            control_line(&s, "STOP 1");
        assert(!s.probe_aborted);
        controlled_cleanup(&s, report[1], cases[i].status, cases[i].aborted);
        assert(s.child_eof && s.child_reaped && s.child_pipe == -1);
        assert(!s.probe_done && !s.ready && !s.authorized && !s.exec_proved && !s.exit_sent);
        if (cases[i].error)
            assert(s.error && strcmp(s.error, cases[i].error) == 0);
        else
            assert(s.stopping && !s.error);
        emit_exit(&s);
        char got[64], expected[64];
        ssize_t n = read(output[0], got, sizeof(got));
        if (cases[i].error && !cases[i].prior_error) {
            int length = snprintf(expected, sizeof(expected), "ERROR 1 %s\n", cases[i].error);
            assert(n == length && memcmp(got, expected, (size_t)n) == 0);
        } else {
            assert(n == -1 && (errno == EAGAIN || errno == EWOULDBLOCK));
        }
        close(output[0]);
        close(output[1]);
    }
}

static void test_managed_exec_cancellation(void)
{
    int output[2], report[2];
    assert(pipe2(output, O_CLOEXEC | O_NONBLOCK) == 0);
    assert(pipe2(report, O_CLOEXEC | O_NONBLOCK) == 0);
    struct init_state s = fake_init(output[1]);
    s.managed = s.isolation_verified = s.probe_done = s.ready = s.authorized = true;
    s.relay = -1;
    s.child = 123;
    s.child_pipe = report[0];
    assert(write(report[1], "R", 1) == 1);
    read_child_report(&s);
    assert(!s.child_eof && !s.error);
    control_line(&s, "STOP 1");
    controlled_cleanup(&s, report[1], SIGKILL, false);
    assert(s.stopping && !s.probe_aborted && !s.exec_proved && !s.exit_sent);
    assert(s.error && strcmp(s.error, "exec_uncertain") == 0);
    char got[64];
    static const char expected[] = "ERROR 1 exec_uncertain\n";
    ssize_t n = read(output[0], got, sizeof(got));
    assert(n == (ssize_t)(sizeof(expected) - 1) && memcmp(got, expected, (size_t)n) == 0);
    close(output[0]);
    close(output[1]);
}

static void test_private_pipes_and_close(void)
{
    int input[2], output[2];
    struct stat st;
    assert(pipe2(input, O_CLOEXEC) == 0);
    assert(pipe2(output, O_CLOEXEC) == 0);
    assert(check_pipe(input[0], O_RDONLY, &st) == 0);
    assert(!aliases_stdio(&st));
    assert(check_pipe(input[1], O_RDONLY, &st) == -1);
    assert(check_pipe(output[1], O_WRONLY, &st) == 0);
    int socketfd[2];
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, socketfd) == 0);
    assert(check_pipe(socketfd[0], O_RDONLY, &st) == -1);
    pid_t child = fork();
    assert(child >= 0);
    if (child == 0) {
        int high = fcntl(input[0], F_DUPFD_CLOEXEC, 256);
        assert(high >= 256);
        assert(dup2(input[0], STDIN_FILENO) == STDIN_FILENO);
        assert(fstat(input[0], &st) == 0 && aliases_stdio(&st));
        int keep = output[1];
        assert(close_except(&keep, 1, true) == 0);
        errno = 0;
        assert(fcntl(high, F_GETFD) == -1 && errno == EBADF);
        errno = 0;
        assert(fcntl(input[0], F_GETFD) == -1 && errno == EBADF);
        assert((fcntl(keep, F_GETFD) & FD_CLOEXEC) != 0);
        assert((fcntl(STDIN_FILENO, F_GETFD) & FD_CLOEXEC) != 0);
        assert(write(keep, "T", 1) == 1);
        _exit(0);
    }
    int status;
    assert(waitpid(child, &status, 0) == child && WIFEXITED(status) && WEXITSTATUS(status) == 0);
    char byte;
    assert(read(output[0], &byte, 1) == 1 && byte == 'T');
    close(socketfd[0]);
    close(socketfd[1]);
    close(input[0]);
    close(input[1]);
    close(output[0]);
    close(output[1]);
}

static void test_ring_half_close(void)
{
    int upstream[2], downstream[2];
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, upstream) == 0);
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, downstream) == 0);
    struct ring ring;
    memset(&ring, 0, sizeof(ring));
    ring.start = BUFFER_SIZE - 137; /* Force ring wrapping and partial transfers. */
    unsigned char sent[3 * BUFFER_SIZE], received[3 * BUFFER_SIZE];
    for (size_t i = 0; i < sizeof(sent); ++i)
        sent[i] = (unsigned char)(i * 17 + 3);
    size_t written = 0, read_count = 0;
    int64_t activity = now_ms();
    bool input_shut = false, output_eof = false;
    int64_t deadline = now_ms() + 3000;
    while (!output_eof && now_ms() < deadline) {
        if (written < sizeof(sent)) {
            ssize_t n = send(upstream[1], sent + written, sizeof(sent) - written, MSG_NOSIGNAL);
            if (n > 0)
                written += (size_t)n;
            else
                assert(n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK));
        } else if (!input_shut) {
            assert(shutdown(upstream[1], SHUT_WR) == 0);
            input_shut = true;
        }
        assert(ring_read(upstream[0], &ring, &activity) == 0);
        assert(ring.length <= BUFFER_SIZE);
        assert(ring_write(downstream[0], &ring, &activity) == 0);
        unsigned char block[8191];
        ssize_t n = recv(downstream[1], block, sizeof(block), 0);
        if (n > 0) {
            assert((size_t)n <= sizeof(received) - read_count);
            memcpy(received + read_count, block, (size_t)n);
            read_count += (size_t)n;
        } else if (n == 0) {
            output_eof = true;
        } else {
            assert(errno == EAGAIN || errno == EWOULDBLOCK);
        }
    }
    assert(output_eof && ring.shut && ring.eof && ring.length == 0);
    assert(read_count == sizeof(sent) && memcmp(sent, received, sizeof(sent)) == 0);
    /* SHUT_WR must not discard traffic in the opposite direction. */
    assert(send(downstream[1], "reverse", 7, MSG_NOSIGNAL) == 7);
    char reverse[8];
    assert(recv(downstream[0], reverse, sizeof(reverse), 0) == 7);
    assert(memcmp(reverse, "reverse", 7) == 0);
    close(upstream[0]);
    close(upstream[1]);
    close(downstream[0]);
    close(downstream[1]);
}

static void test_active_owner_close(bool full_close)
{
    int uds[2], tcp[2];
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, uds) == 0);
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, tcp) == 0);
    struct active_connection c = {.used = true, .tcp = tcp[0], .uds = uds[0], .activity = now_ms()};
    static const char response[] = "completed-response";
    assert(send(uds[1], response, sizeof(response), MSG_NOSIGNAL) == (ssize_t)sizeof(response));
    if (full_close)
        close(uds[1]);
    else
        assert(shutdown(uds[1], SHUT_WR) == 0);
    char received[sizeof(response)];
    size_t total = 0;
    bool eof = false;
    int64_t deadline = now_ms() + 1000;
    while (!eof && now_ms() < deadline) {
        if (c.used) {
            struct pollfd pending = {c.uds, POLLIN, 0};
            assert(poll(&pending, 1, 10) >= 0);
            active_event(&c, false, pending.revents);
            if (c.used)
                active_event(&c, true, POLLOUT);
        }
        char block[64];
        ssize_t n = recv(tcp[1], block, sizeof(block), 0);
        if (n > 0) {
            assert((size_t)n <= sizeof(received) - total);
            memcpy(received + total, block, (size_t)n);
            total += (size_t)n;
        } else if (n == 0) {
            eof = true;
        } else {
            assert(errno == EAGAIN || errno == EWOULDBLOCK);
        }
    }
    assert(eof && total == sizeof(response) && memcmp(received, response, total) == 0);
    if (full_close) {
        assert(!c.used);
    } else {
        assert(c.used && !c.to_uds.eof);
        assert(send(tcp[1], "reverse", 7, MSG_NOSIGNAL) == 7);
        active_event(&c, true, POLLIN);
        active_event(&c, false, POLLOUT);
        char reverse[8];
        assert(recv(uds[1], reverse, sizeof(reverse), 0) == 7);
        assert(memcmp(reverse, "reverse", 7) == 0);
        close(uds[1]);
        close_active(&c);
    }
    close(tcp[1]);
}

static void test_accept_room(void)
{
    assert(PENDING_MAX == 128);
    struct relay_state *state = calloc(1, sizeof(*state));
    assert(state);
    int pairs[PENDING_MAX + 1][2];
    assert(accept_room(state));
    for (size_t i = 0; i < PENDING_MAX; ++i) {
        assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, pairs[i]) == 0);
        start_overload(&state->pending[i], pairs[i][0]);
        assert(accept_room(state)); /* The extra slot is refusal-only. */
    }
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC,
                      0, pairs[PENDING_MAX]) == 0);
    start_overload(&state->overload, pairs[PENDING_MAX][0]);
    assert(!accept_room(state));

    /* A real queued TCP client must remain unaccepted while all 129 slots are
     * owned, even though there is space in the active forwarding table. */
    state->listener = socket(AF_INET, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    assert(state->listener >= 0);
    struct sockaddr_in address = {.sin_family = AF_INET, .sin_addr.s_addr = htonl(INADDR_LOOPBACK)};
    assert(bind(state->listener, (struct sockaddr *)&address, sizeof(address)) == 0);
    assert(listen(state->listener, 1) == 0);
    socklen_t length = sizeof(address);
    assert(getsockname(state->listener, (struct sockaddr *)&address, &length) == 0);
    int client = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
    assert(client >= 0);
    assert(connect(client, (struct sockaddr *)&address, length) == 0);
    assert(accept_pending(state, "/not-used-while-full") == 0);
    assert(!accept_room(state));
    int queued = accept4(state->listener, NULL, NULL, SOCK_NONBLOCK | SOCK_CLOEXEC);
    assert(queued >= 0); /* accept_pending did not consume or close it. */
    close(queued);
    close(client);
    close(state->listener);
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ? &state->overload : &state->pending[i];
        assert(p->used && p->tcp == pairs[i][0] && p->uds == -1);
        assert(fcntl(p->tcp, F_GETFD) >= 0);
    }

    /* Both kinds of vacancies independently reopen admission. */
    close_pending(&state->pending[PENDING_MAX / 2]);
    assert(accept_room(state) && state->overload.used);
    close(pairs[PENDING_MAX / 2][1]);
    assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC,
                      0, pairs[PENDING_MAX / 2]) == 0);
    start_overload(&state->pending[PENDING_MAX / 2], pairs[PENDING_MAX / 2][0]);
    assert(!accept_room(state));
    close_pending(&state->overload);
    assert(accept_room(state));
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ? &state->overload : &state->pending[i];
        close_pending(p);
        close(pairs[i][1]);
    }
    free(state);
}

static void test_poll_pending_absolute_expiry(void)
{
    struct relay_state *state = calloc(1, sizeof(*state));
    assert(state);
    int tcp[PENDING_MAX + 1][2], uds[PENDING_MAX][2];
    int64_t expiry = now_ms() + OVERLOAD_MS;
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ? &state->overload : &state->pending[i];
        assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, tcp[i]) == 0);
        start_overload(p, tcp[i][0]);
        p->deadline = expiry;
        if (i < PENDING_MAX) {
            uds[i][0] = uds[i][1] = -1;
            if (i % 2 == 0) {
                assert(socketpair(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, uds[i]) == 0);
                p->uds = uds[i][0];
            } else {
                p->sent = sizeof(overload_response) - 1;
                p->shut = true;
                if (i % 4 == 1)
                    p->eof = true;
                else
                    p->drained = OVERLOAD_DRAIN_MAX;
                assert(pending_events(p) == 0);
            }
        }
    }
    assert(!accept_room(state));
    struct pollfd fds[RELAY_POLL_MAX] = {{.fd = -1}, {.fd = -1}};
    struct poll_ref refs[RELAY_POLL_MAX] = {{0, 0}, {1, 0}};
    size_t count = poll_pending(state, fds, refs, 2, expiry - 1);
    assert(count == 2 + PENDING_MAX / 2 + 1);
    assert(fds[0].fd == -1 && fds[1].fd == -1);
    for (size_t i = 0; i < PENDING_MAX / 2; ++i) {
        assert(refs[2 + i].kind == 2 && refs[2 + i].slot == 2 * i);
        assert(fds[2 + i].fd == uds[2 * i][0] && fds[2 + i].events == POLLOUT);
    }
    assert(refs[count - 1].kind == 5 && refs[count - 1].slot == PENDING_MAX);
    assert(fds[count - 1].fd == tcp[PENDING_MAX][0]);
    assert(fds[count - 1].events == (POLLIN | POLLOUT));
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ? &state->overload : &state->pending[i];
        assert(p->used && p->deadline == expiry && fcntl(tcp[i][0], F_GETFD) >= 0);
    }

    /* Equality expires every slot, including zero-event FIN/EOF and capped
     * drains. Use an absolute timestamp: no sleeps or event-dependent expiry. */
    assert(poll_pending(state, fds, refs, 2, expiry) == 2);
    assert(accept_room(state));
    for (size_t i = 0; i <= PENDING_MAX; ++i) {
        struct pending_connection *p = i == PENDING_MAX ? &state->overload : &state->pending[i];
        assert(!p->used);
        errno = 0;
        assert(fcntl(tcp[i][0], F_GETFD) == -1 && errno == EBADF);
        char byte;
        assert(recv(tcp[i][1], &byte, 1, 0) == 0);
        close(tcp[i][1]);
        if (i < PENDING_MAX && uds[i][0] >= 0) {
            errno = 0;
            assert(fcntl(uds[i][0], F_GETFD) == -1 && errno == EBADF);
            assert(recv(uds[i][1], &byte, 1, 0) == 0);
            close(uds[i][1]);
        }
    }
    assert(poll_pending(state, fds, refs, 2, expiry + 1) == 2);
    free(state);
}

static void test_managed_filter_and_gate(void)
{
    struct sock_filter code[FILTER_MAX];
    struct seccomp_data data;
    memset(&data, 0, sizeof(data));
    data.arch = NATIVE_ARCH;
    size_t length = build_workload_filter_mode(code, FILTER_MAX, -1, false);
    assert(length);
    const int sockets[][3] = {{AF_UNIX, SOCK_STREAM, 0}, {AF_INET, SOCK_DGRAM, IPPROTO_UDP},
                             {AF_NETLINK, SOCK_RAW, 0}};
    for (size_t i = 0; i < sizeof(sockets) / sizeof(sockets[0]); ++i) {
        data.nr = SYS_socket;
        for (int arg = 0; arg < 3; ++arg)
            data.args[arg] = (uint64_t)sockets[i][arg];
        assert(evaluate(code, length, &data) == SECCOMP_RET_ALLOW);
    }
    data.nr = SYS_socketpair;
    assert(evaluate(code, length, &data) == SECCOMP_RET_ALLOW);
    data.nr = SYS_kill;
    data.args[0] = 1;
    assert(evaluate(code, length, &data) == RET_DENY);
    data.args[0] = 2;
    assert(evaluate(code, length, &data) == SECCOMP_RET_ALLOW);
    data.nr = SYS_unshare;
    assert(evaluate(code, length, &data) == RET_DENY);
    struct init_state s = fake_init(-1);
    s.managed = true;
    s.ready = true;
    control_line(&s, "STOP 1");
    assert(s.stopping && !s.authorized && !s.error);
    control_line(&s, "GO 1");
    assert(!s.authorized && s.error);
}

static void test_managed_payload(void)
{
    /* Keep arbitrary cwd/env/argv bytes structured and literal. */
    static const char fields[] = "/workspace\0/usr/bin/python3\0/.confine/staging/a.py\0VALUE=quote'\n$(x)\0";
    unsigned char data[16 + sizeof(fields) - 1];
    memcpy(data, "CFMW0001", 8);
    uint32_t argc = 2, envc = 1;
    memcpy(data + 8, &argc, 4);
    memcpy(data + 12, &envc, 4);
    memcpy(data + 16, fields, sizeof(fields) - 1);
    for (int sealed = 0; sealed <= 1; ++sealed) {
        int fd = (int)syscall(SYS_memfd_create, "test-payload", 3U);
        assert(fd >= 0);
        assert(write(fd, data, sizeof(data)) == (ssize_t)sizeof(data));
        if (sealed)
            assert(fcntl(fd, F_ADD_SEALS, F_SEAL_SEAL | F_SEAL_WRITE | F_SEAL_GROW | F_SEAL_SHRINK) == 0);
        struct init_state s = fake_init(-1);
        int result = read_workload(&s, fd);
        if (!sealed) {
            assert(result == -1);
            close(fd);
        } else {
            assert(result == 0 && strcmp(s.cwd, "/workspace") == 0);
            assert(strcmp(s.argv[0], "/usr/bin/python3") == 0 && !s.argv[2]);
            assert(strcmp(s.env[0], "VALUE=quote'\n$(x)") == 0 && !s.env[1]);
            errno = 0;
            assert(fcntl(fd, F_GETFD) == -1 && errno == EBADF);
            free(s.argv); free(s.env); free(s.workload_data);
        }
    }
}

int main(void)
{
    test_filter();
    test_managed_filter_and_gate();
    test_managed_payload();
    test_parsing();
    test_control();
    test_exec_protocol();
    test_real_exec_fast_exit();
    test_real_exec_live_exe();
    test_real_exec_enoent();
    test_real_exec_entry_kill();
    test_managed_probe_cancellation();
    test_managed_exec_cancellation();
    test_private_pipes_and_close();
    test_ring_half_close();
    test_active_owner_close(true);
    test_active_owner_close(false);
    test_accept_room();
    test_poll_pending_absolute_expiry();
    puts("confine-helper local tests passed (real exec-syscall/resolver coverage; not namespace isolation proof)");
    return 0;
}
