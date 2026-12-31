// Preloaded into a process, this stands between the Blood library and the files
// of one database. It logs each change to them and can fail, tear or stop at
// one of them.
//   V2_DATABASE  resolved path of the database. PATH and PATH-wal are watched.
//   V2_LOG       receives every write, sync and truncation that happened
//   V2_FAULT     holds at most one fault, "TAG OP FILE N ACTION", and may change
//                while the process runs. The new text starts a new count.
//     OP      write, sync, truncate or read
//     FILE    main or wal
//     N       the N-th such call fails, with a "+" every later one too
//     ACTION  an errno, "kill" before the call, or "tear" to kill after half of
//             a write
// V2_FAULT.fired gets the TAG once the fault has happened.
// The -shm file is mapped memory and no call here shows its changes.
#ifndef __APPLE__
#define _GNU_SOURCE
#include <sys/syscall.h>
#endif
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <unistd.h>

#ifdef __APPLE__
#define REAL_WRITE write
#define REAL_PWRITE pwrite
#define REAL_READ read
#define REAL_PREAD pread
#define REAL_FSYNC fsync
#define REAL_FTRUNCATE ftruncate
#define HOOK(name) hook_##name
#define INSTALL(name) \
  __attribute__((used, section("__DATA,__interpose"))) static const struct { const void *new, *old; } \
  install_##name = {(const void *)hook_##name, (const void *)name}
#else
// On x86-64 these take the arguments of the C functions.
#define REAL_WRITE(fd, p, n) syscall(SYS_write, fd, p, n)
#define REAL_PWRITE(fd, p, n, at) syscall(SYS_pwrite64, fd, p, n, at)
#define REAL_READ(fd, p, n) syscall(SYS_read, fd, p, n)
#define REAL_PREAD(fd, p, n, at) syscall(SYS_pread64, fd, p, n, at)
#define REAL_FSYNC(fd) (int)syscall(SYS_fsync, fd)
#define REAL_FTRUNCATE(fd, n) (int)syscall(SYS_ftruncate, fd, n)
#define HOOK(name) name
#define INSTALL(name) _Static_assert(1, "")
#endif

enum { WRITE = 1, SYNC, TRUNCATE, READ };
static const char *const names[] = {"", "write", "sync", "truncate", "read"};
enum { OTHER, MAIN, WAL };

static pthread_mutex_t mutex = PTHREAD_MUTEX_INITIALIZER;
static char current[128]; // the text of V2_FAULT that count belongs to
static long count;

static void need(int ok) {
  if (!ok) abort(); // a gap in the log would pass for no activity
}

static int which(int fd) {
  const char *database = getenv("V2_DATABASE");
  if (!database || fd <= 2) return OTHER;
  char path[4096] = "";
  int saved = errno;
#ifdef __APPLE__
  if (fcntl(fd, F_GETPATH, path) != 0) path[0] = 0;
#else
  char link[64];
  snprintf(link, sizeof link, "/proc/self/fd/%d", fd);
  ssize_t length = readlink(link, path, sizeof path - 1);
  path[length < 0 ? 0 : length] = 0;
#endif
  errno = saved;
  size_t n = strlen(database);
  if (strncmp(path, database, n) != 0) return OTHER;
  return !path[n] ? MAIN : !strcmp(path + n, "-wal") ? WAL : OTHER;
}

static void append(const char *path, const void *head, size_t head_size, const void *data, size_t n) {
  int fd = open(path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0600);
  need(fd >= 0 && REAL_WRITE(fd, head, head_size) == (ssize_t)head_size);
  need(!n || REAL_WRITE(fd, data, n) == (ssize_t)n);
  close(fd);
}

static void record(int op, int file, off_t at, const void *data, size_t n) {
  const char *path = getenv("V2_LOG");
  uint64_t head[4] = {(uint64_t)op, (uint64_t)file, (uint64_t)at, n};
  if (path) append(path, head, sizeof head, data, n);
}

enum { GO = 0, KILL = -1, TEAR = -2 }; // or an errno

// Called with the mutex held.
static int fault(int op, int file) {
  const char *path = getenv("V2_FAULT");
  if (!path) return GO;
  char text[sizeof current] = "";
  int fd = open(path, O_RDONLY | O_CLOEXEC);
  if (fd < 0) return GO;
  need(REAL_READ(fd, text, sizeof text - 1) >= 0);
  close(fd);
  if (strcmp(text, current)) {
    strcpy(current, text);
    count = 0;
  }
  char tag[32], on[16], in[16], when[16], action[16];
  if (!*text) return GO;
  need(sscanf(text, "%31s %15s %15s %15s %15s", tag, on, in, when, action) == 5);
  if (strcmp(on, names[op]) || strcmp(in, file == MAIN ? "main" : "wal")) return GO;
  long n = strtol(when, NULL, 10);
  count++;
  if (count < n || (count > n && !strchr(when, '+'))) return GO;
  char fired[4096];
  need(snprintf(fired, sizeof fired, "%s.fired", path) < (int)sizeof fired);
  append(fired, tag, strlen(tag), "\n", 1);
  if (!strcmp(action, "kill")) return KILL;
  if (!strcmp(action, "tear")) return TEAR;
  int code = atoi(action);
  need(code > 0);
  return code;
}

static void stop(void) {
  kill(getpid(), SIGKILL);
  for (;;) pause();
}

static ssize_t do_write(int fd, const void *p, size_t n, off_t at, int positioned) {
  int file = which(fd);
  if (!file) return positioned ? REAL_PWRITE(fd, p, n, at) : REAL_WRITE(fd, p, n);
  pthread_mutex_lock(&mutex);
  if (!positioned) at = lseek(fd, 0, SEEK_CUR);
  int verdict = fault(WRITE, file);
  if (verdict == KILL) stop();
  if (verdict == TEAR) n /= 2;
  ssize_t done = -1;
  if (verdict > 0) {
    errno = verdict;
  } else {
    done = positioned ? REAL_PWRITE(fd, p, n, at) : REAL_WRITE(fd, p, n);
    int saved = errno;
    if (done > 0) record(WRITE, file, at, p, (size_t)done);
    errno = saved;
  }
  if (verdict == TEAR) stop();
  pthread_mutex_unlock(&mutex);
  return done;
}

static ssize_t do_read(int fd, void *p, size_t n, off_t at, int positioned) {
  int file = which(fd);
  if (file) {
    pthread_mutex_lock(&mutex);
    int verdict = fault(READ, file);
    pthread_mutex_unlock(&mutex);
    if (verdict == KILL || verdict == TEAR) stop();
    if (verdict > 0) {
      errno = verdict;
      return -1;
    }
  }
  return positioned ? REAL_PREAD(fd, p, n, at) : REAL_READ(fd, p, n);
}

static int do_sync(int fd) {
  int file = which(fd);
  if (!file) return REAL_FSYNC(fd);
  pthread_mutex_lock(&mutex);
  int verdict = fault(SYNC, file), done = -1;
  if (verdict == KILL || verdict == TEAR) stop();
  if (verdict > 0) {
    errno = verdict;
  } else {
    done = REAL_FSYNC(fd);
    if (!done) record(SYNC, file, 0, NULL, 0);
  }
  pthread_mutex_unlock(&mutex);
  return done;
}

static int do_truncate(int fd, off_t size) {
  int file = which(fd);
  if (!file) return REAL_FTRUNCATE(fd, size);
  pthread_mutex_lock(&mutex);
  int verdict = fault(TRUNCATE, file), done = -1;
  if (verdict == KILL || verdict == TEAR) stop();
  if (verdict > 0) {
    errno = verdict;
  } else {
    done = REAL_FTRUNCATE(fd, size);
    if (!done) record(TRUNCATE, file, size, NULL, 0);
  }
  pthread_mutex_unlock(&mutex);
  return done;
}

ssize_t HOOK(write)(int fd, const void *p, size_t n) { return do_write(fd, p, n, 0, 0); }
INSTALL(write);
ssize_t HOOK(pwrite)(int fd, const void *p, size_t n, off_t at) { return do_write(fd, p, n, at, 1); }
INSTALL(pwrite);
ssize_t HOOK(read)(int fd, void *p, size_t n) { return do_read(fd, p, n, 0, 0); }
INSTALL(read);
ssize_t HOOK(pread)(int fd, void *p, size_t n, off_t at) { return do_read(fd, p, n, at, 1); }
INSTALL(pread);
int HOOK(fsync)(int fd) { return do_sync(fd); }
INSTALL(fsync);
int HOOK(ftruncate)(int fd, off_t size) { return do_truncate(fd, size); }
INSTALL(ftruncate);
#ifndef __APPLE__
ssize_t pwrite64(int fd, const void *p, size_t n, off64_t at) { return do_write(fd, p, n, at, 1); }
ssize_t pread64(int fd, void *p, size_t n, off64_t at) { return do_read(fd, p, n, at, 1); }
int fdatasync(int fd) { return do_sync(fd); }
int ftruncate64(int fd, off64_t size) { return do_truncate(fd, size); }
#endif
