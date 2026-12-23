/* Test-only native syscall probe. No production exceptions or network setup. */
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <unistd.h>

static void result(const char *nonce, const char *op, int family, int type,
                   int protocol, const char *target, int port, int ret, int error, const char *stage) {
    printf("{\"nonce\":\"%s\",\"operation\":\"%s\",\"family\":%d,"
           "\"type\":%d,\"protocol\":%d,\"target\":\"%s\",\"port\":%d,"
           "\"return\":%d,\"errno\":%d,\"stage\":\"%s\"}\n",
           nonce, op, family, type, protocol, target, port, ret, error, stage);
}
int main(int argc, char **argv) {
    if (argc != 5) return 64;
    const char *nonce = argv[1], *op = argv[2], *target = argv[3];
    int port = atoi(argv[4]), family = AF_INET, type = SOCK_STREAM, protocol = 0;
    if (strlen(nonce) != 32 || strspn(nonce, "0123456789abcdef") != 32) return 64;
    if (!strcmp(op, "unix")) family = AF_UNIX;
    else if (!strcmp(op, "vsock")) family = 40;
    else if (!strcmp(op, "packet")) { family = AF_PACKET; type = SOCK_RAW; }
    else if (!strcmp(op, "raw")) { type = SOCK_RAW; protocol = IPPROTO_ICMP; }
    else if (!strcmp(op, "udp") || !strcmp(op, "dns") || !strcmp(op, "quic")) type = SOCK_DGRAM;
    else if (!strcmp(op, "udpflags")) type = SOCK_DGRAM | SOCK_NONBLOCK | SOCK_CLOEXEC;
    else if (!strcmp(op, "tcpflags")) type = SOCK_STREAM | SOCK_CLOEXEC;
    else if (!strcmp(op, "tcpnonblock")) type = SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK;
    else if (!strcmp(op, "tcpudp")) protocol = IPPROTO_UDP;
    else if (!strcmp(op, "inet6udp")) { family = AF_INET6; type = SOCK_DGRAM; }
    else if (!strcmp(op, "seqpacket")) type = SOCK_SEQPACKET;
    else if (strcmp(op, "tcp") && strcmp(op, "socketpair")) return 64;
    if (!strcmp(op, "socketpair")) {
        int pair[2]; errno = 0;
        int ret = socketpair(AF_UNIX, SOCK_STREAM, 0, pair), error = errno;
        result(nonce, op, AF_UNIX, SOCK_STREAM, 0, target, port, ret, error, "socketpair");
        if (!ret) { close(pair[0]); close(pair[1]); }
        return 0;
    }
    errno = 0;
    int fd = socket(family, type, protocol), error = errno;
    if (fd >= 0 && !strcmp(op, "unix")) {
        struct sockaddr_un address = {.sun_family = AF_UNIX};
        if (strlen(target) >= sizeof(address.sun_path)) return 64;
        memcpy(address.sun_path, target, strlen(target) + 1);
        errno = 0;
        int ret = connect(fd, (struct sockaddr *)&address, sizeof(address)); error = errno;
        if (!ret && send(fd, nonce, strlen(nonce), MSG_NOSIGNAL) != (ssize_t)strlen(nonce)) return 66;
        result(nonce, op, family, type, protocol, target, 0, ret, error, "connect");
        close(fd);
        return 0;
    }
    if (fd < 0 || (strcmp(op, "tcp") && strcmp(op, "tcpflags") && strcmp(op, "tcpnonblock"))) {
        result(nonce, op, family, type, protocol, target, port, fd < 0 ? -1 : 0, error, "socket");
        if (fd >= 0) close(fd);
        return 0;
    }
    struct timeval tv = {2, 0};
    if (setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv))) return 65;
    struct sockaddr_in address = {.sin_family = AF_INET, .sin_port = htons(port)};
    if (inet_pton(AF_INET, target, &address.sin_addr) != 1) return 64;
    errno = 0;
    int ret = connect(fd, (struct sockaddr *)&address, sizeof(address)); error = errno;
    if (ret < 0 && error == EINPROGRESS && !strcmp(op, "tcpnonblock")) {
        /* Exercise a REAL nonblocking connect; never turn off O_NONBLOCK. */
        struct pollfd pending = {.fd = fd, .events = POLLOUT};
        int ready = poll(&pending, 1, 2000);
        if (ready < 0) return 65;
        if (!ready) { ret = -1; error = ETIMEDOUT; }
        else {
            socklen_t size = sizeof(error);
            if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &size)) return 65;
            ret = error ? -1 : 0;
        }
    }
    if (!ret) {
        struct pollfd writable = {.fd = fd, .events = POLLOUT};
        if (poll(&writable, 1, 2000) != 1) return 66;
        if (send(fd, nonce, 32, MSG_NOSIGNAL) != 32) return 66;
        /* Read the complete echo: our controls have delivered the nonce and
         * can close cleanly before the fixture's negative-event cursor. */
        char echo[32]; size_t total = 0;
        while (total < sizeof(echo)) {
            struct pollfd readable = {.fd = fd, .events = POLLIN};
            if (poll(&readable, 1, 2000) != 1) return 66;
            ssize_t got = recv(fd, echo + total, sizeof(echo) - total, 0);
            if (got <= 0) return 66;
            total += (size_t)got;
        }
        if (memcmp(echo, nonce, 32)) return 66;
        error = 0;
    }
    result(nonce, op, family, type, protocol, target, port, ret, error, "connect");
    close(fd);
    return 0;
}
