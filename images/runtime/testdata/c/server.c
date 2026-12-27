// The C sample of TestRuntimeImage/native-c-runs and TestNativeCalls (arena plan P2.8 container lending T10, T12): what a
// small game server in C does with the C library. It answers on every port of ARENA_PORTS over UDP and TCP, and prints one
// JSON object once it has tried the rest. Linked to a library of its own, without a run path.
#define _GNU_SOURCE
#include <arpa/inet.h>
#include <dlfcn.h>
#include <gnu/libc-version.h>
#include <netdb.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/epoll.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

int beside(void);

static void *count(void *n) {
  __atomic_add_fetch((int *)n, 1, __ATOMIC_SEQ_CST);
  return NULL;
}

// open_port listens on one port on every interface.
static int open_port(int type, int port) {
  int fd = socket(AF_INET, type, 0), on = 1;
  struct sockaddr_in at = {.sin_family = AF_INET, .sin_port = htons((unsigned short)port), .sin_addr.s_addr = INADDR_ANY};
  setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof on);
  if (fd < 0 || bind(fd, (struct sockaddr *)&at, sizeof at) || (type == SOCK_STREAM && listen(fd, 16))) return -1;
  return fd;
}

// roots counts the CA certificates OpenSSL finds by itself, in the image's library.
static int roots(void) {
  void *ssl = dlopen("libssl.so.3", RTLD_NOW | RTLD_GLOBAL), *crypto = dlopen("libcrypto.so.3", RTLD_NOW);
  if (!ssl || !crypto) return -1;
  void *(*make)(void) = dlsym(crypto, "X509_STORE_new"), *(*objects)(void *) = dlsym(crypto, "X509_STORE_get0_objects");
  int (*defaults)(void *) = dlsym(crypto, "X509_STORE_set_default_paths"), (*num)(void *) = dlsym(crypto, "OPENSSL_sk_num");
  void *store = make();
  return defaults(store) ? num(objects(store)) : -1;
}

int main(void) {
  signal(SIGPIPE, SIG_IGN);
  int threads = 0, ports = 0, poll = epoll_create1(0);
  pthread_t t[8];
  for (int i = 0; i < 8; i++) pthread_create(&t[i], NULL, count, &threads);
  for (int i = 0; i < 8; i++) pthread_join(t[i], NULL);

  char list[256];
  snprintf(list, sizeof list, "%s", getenv("ARENA_PORTS") ? getenv("ARENA_PORTS") : "7001");
  for (char *p = strtok(list, ","); p; p = strtok(NULL, ",")) {
    int fds[2] = {open_port(SOCK_DGRAM, atoi(p)), open_port(SOCK_STREAM, atoi(p))};
    for (int i = 0; i < 2; i++) {
      struct epoll_event e = {.events = EPOLLIN, .data.fd = fds[i]};
      if (fds[i] >= 0 && !epoll_ctl(poll, EPOLL_CTL_ADD, fds[i], &e)) ports++;
    }
  }

  // The agent's name, by the resolver the image's nsswitch.conf sets.
  char host[128] = "";
  if (getenv("AGENT_URL")) sscanf(getenv("AGENT_URL"), "http://%127[^:/]", host);
  struct addrinfo hints = {.ai_socktype = SOCK_STREAM, .ai_flags = AI_ADDRCONFIG}, *found = NULL;
  int resolved = !getaddrinfo(host, "7070", &hints, &found), connected = 0;
  if (resolved) {
    int fd = socket(found->ai_family, SOCK_STREAM, 0);
    connected = !connect(fd, found->ai_addr, found->ai_addrlen);
    close(fd);
  }

  // Summer in Rome is two hours ahead of UTC: the image's time zones.
  setenv("TZ", "Europe/Rome", 1);
  time_t july = 1783080000;
  struct tm local;
  localtime_r(&july, &local);

  FILE *f = fopen("save.txt", "w"); // in its working directory, /data/home
  int saved = f && fputs("saved\n", f) >= 0 && !fclose(f);

  printf("{\"glibc\":\"%s\",\"beside\":%d,\"threads\":%d,\"ports\":%d,\"resolved\":%d,\"connected\":%d,\"zone\":%ld,\"saved\":%d,\"roots\":%d}\n",
         gnu_get_libc_version(), beside(), threads, ports, resolved, connected, local.tm_gmtoff, saved, roots());
  fflush(stdout);
  for (;;) {
    struct epoll_event e;
    if (epoll_wait(poll, &e, 1, -1) != 1) continue;
    char b[1200];
    struct sockaddr_storage from;
    socklen_t n = sizeof from;
    ssize_t got = recvfrom(e.data.fd, b, sizeof b, MSG_DONTWAIT, (struct sockaddr *)&from, &n);
    if (got > 0) {
      sendto(e.data.fd, b, (size_t)got, 0, (struct sockaddr *)&from, n);
      continue;
    }
    int fd = accept(e.data.fd, NULL, NULL);
    if (fd >= 0) close(fd);
  }
}
