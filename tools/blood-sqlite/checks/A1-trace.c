// Preloaded into a process, this writes every successful open and every
// statement that reaches the Blood library to the file named by BSQLITE_TRACE.
//   open PID HANDLE MODE WAL FOREIGN_KEYS BUSY_MS PATH
//   call PID HANDLE SQL
// The SQL is cut at 200 bytes and its line breaks become spaces. For fixtures
// only, since a trace can contain user data.
// It also reports a memory fault outside Go code on stderr. Go itself says nothing
// about one on a thread that it did not start, such as the library's timer.
#ifndef __APPLE__
#define _GNU_SOURCE
#endif
#include <dlfcn.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>
#ifndef __APPLE__
#include <ucontext.h>
#endif
#include "bsqlite_v1.h"

#define DONE 101u

static void say(const char *line, int n) {
  if (n > 0 && write(STDERR_FILENO, line, n) != n) _exit(99);
}

// Go keeps a handler that was there first and passes it the faults outside Go code.
static void report(int number, siginfo_t *info, void *context) {
  ucontext_t *c = context;
#ifdef __APPLE__
  void *pc = (void *)__darwin_arm_thread_state64_get_pc(c->uc_mcontext->__ss);
#else
  void *pc = (void *)c->uc_mcontext.gregs[REG_RIP];
#endif
  char line[512];
  say(line, snprintf(line, sizeof line, "trace: signal %d code %d at address %p, pc %p\n", number, info->si_code,
                     info->si_addr, pc));
  // The loader may be what failed, so its answer comes last. The names of the
  // file and of the symbol are cut, to leave the line whole.
  Dl_info where;
  if (dladdr(pc, &where) && where.dli_fname)
    say(line, snprintf(line, sizeof line, "trace: in %.200s+0x%lx, after %.100s\n", where.dli_fname,
                       (unsigned long)((char *)pc - (char *)where.dli_fbase), where.dli_sname ? where.dli_sname : "?"));
  // The instruction runs again and ends the process as it would have.
  signal(number, SIG_DFL);
}

__attribute__((constructor)) static void report_faults(void) {
  struct sigaction a = {.sa_sigaction = report, .sa_flags = SA_SIGINFO | SA_ONSTACK};
  sigemptyset(&a.sa_mask);
  if (sigaction(SIGSEGV, &a, NULL) || sigaction(SIGBUS, &a, NULL)) abort();
}

static void *fault(void *page) {
  *(volatile char *)page = 1;
  return NULL;
}

// For the test of the report.
static void fault_on_a_foreign_thread(void) {
  pthread_t thread;
  void *page = mmap(NULL, 4096, PROT_NONE, MAP_PRIVATE | MAP_ANON, -1, 0);
  if (page == MAP_FAILED || pthread_create(&thread, NULL, fault, page)) abort();
  pthread_join(thread, NULL);
}

static void record(const char *head, const uint8_t *text, size_t n) {
  const char *path = getenv("BSQLITE_TRACE");
  if (!path) return;
  char line[4096];
  int used = snprintf(line, sizeof line, "%s ", head);
  if (n > sizeof line - used - 1) n = sizeof line - used - 1;
  for (size_t i = 0; i < n; i++) line[used++] = text[i] < ' ' ? ' ' : (char)text[i];
  line[used++] = '\n';
  // One append per line keeps the lines of several threads apart.
  int fd = open(path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0600);
  if (fd < 0 || write(fd, line, used) != used) abort(); // a gap would pass for no activity
  close(fd);
}

static void record_call(uint64_t db, const uint8_t *sql, size_t n) {
  char head[64];
  snprintf(head, sizeof head, "call %d %llu", (int)getpid(), (unsigned long long)db);
  record(head, sql, n < 200 ? n : 200);
}

#ifdef __APPLE__
#define REAL(name) name
#define TRACED(name) traced_##name
#define INSTALL(name) \
  __attribute__((used, section("__DATA,__interpose"))) static const struct { const void *new, *old; } \
  install_##name = {(const void *)traced_##name, (const void *)name}
#else
#define REAL(name) ((__typeof__(&name))dlsym(RTLD_NEXT, #name))
#define TRACED(name) name
#define INSTALL(name) _Static_assert(1, "")
#endif

uint32_t TRACED(bsqlite_v1_open)(uint64_t request, const uint8_t *path, size_t path_len, uint32_t mode, uint32_t wal,
                                 uint32_t synchronous, uint32_t foreign_keys, uint32_t busy_ms, uint64_t *handle,
                                 size_t handle_len, uint8_t *err, size_t err_len) {
  uint32_t status = REAL(bsqlite_v1_open)(request, path, path_len, mode, wal, synchronous, foreign_keys, busy_ms,
                                          handle, handle_len, err, err_len);
  if (status == DONE) {
    char head[128];
    snprintf(head, sizeof head, "open %d %llu %u %u %u %u", (int)getpid(), (unsigned long long)*handle, mode, wal,
             foreign_keys, busy_ms);
    record(head, path, path_len);
    if (getenv("BSQLITE_TRACE_FAULT")) fault_on_a_foreign_thread();
  }
  return status;
}
INSTALL(bsqlite_v1_open);

uint32_t TRACED(bsqlite_v1_exec)(uint64_t request, uint64_t db, const uint8_t *sql, size_t sql_len, uint8_t *err,
                                 size_t err_len) {
  uint32_t status = REAL(bsqlite_v1_exec)(request, db, sql, sql_len, err, err_len);
  if (status == DONE) record_call(db, sql, sql_len);
  return status;
}
INSTALL(bsqlite_v1_exec);

uint32_t TRACED(bsqlite_v1_prepare)(uint64_t request, uint64_t db, const uint8_t *sql, size_t sql_len, uint64_t *stmt,
                                    size_t stmt_len, uint8_t *err, size_t err_len) {
  uint32_t status = REAL(bsqlite_v1_prepare)(request, db, sql, sql_len, stmt, stmt_len, err, err_len);
  if (status == DONE) record_call(db, sql, sql_len);
  return status;
}
INSTALL(bsqlite_v1_prepare);
