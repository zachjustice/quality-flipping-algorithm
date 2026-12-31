#include "db_flat.c"
#include <unistd.h>
#include <sys/wait.h>

#define REQUIRE(x) do { if (!(x)) { fprintf(stderr, "line %d: %s failed\n", __LINE__, #x); exit(1); } } while (0)
#define BYTES(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
typedef uint8_t Error[BSQ_ERROR_SIZE];

static void expect(uint64_t h, const char *sql, const char *value) {
    sqlite3_stmt *s = NULL;
    REQUIRE(h);
    REQUIRE(sqlite3_prepare_v2((sqlite3 *)(uintptr_t)h, sql, -1, &s, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_step(s) == SQLITE_ROW);
    REQUIRE(!strcmp((const char *)sqlite3_column_text(s, 0), value));
    REQUIRE(sqlite3_step(s) == SQLITE_DONE);
    REQUIRE(sqlite3_finalize(s) == SQLITE_OK);
}

// Simulate SQLite silently ignoring an assignment or omitting a readback.
static const char *ignored;
static int ignore_pragma(void *ctx, int action, const char *name, const char *arg,
                         const char *schema, const char *source) {
    if (action == SQLITE_PRAGMA && !strcmp(name, ignored) &&
        (arg || !strcmp(name, "busy_timeout"))) return SQLITE_IGNORE;
    return SQLITE_OK;
}

static int install(sqlite3 *db, char **error, const sqlite3_api_routines *api) {
    return sqlite3_set_authorizer(db, ignore_pragma, NULL);
}

// Independent processes cannot rely on the bridge's startup mutex.
static void first_opens(void) {
    int start[2], ready[2];
    REQUIRE(!pipe(start) && !pipe(ready));
    enum { peers = 6 };
    for (int i = 0; i < peers; ++i) {
        pid_t pid = fork();
        REQUIRE(pid >= 0);
        if (!pid) {
            alarm(10);
            char signal;
            REQUIRE(write(ready[1], "r", 1) == 1);
            REQUIRE(read(start[0], &signal, 1) == 1);
            Error e = {0};
            uint64_t h = bsq_open(BYTES("cold.db"), 0, OUT(e));
            REQUIRE(h && !bsq_error_code(OUT(e)));
            expect(h, "PRAGMA journal_mode", "wal");
            expect(h, "PRAGMA synchronous", "2");
            expect(h, "PRAGMA foreign_keys", "1");
            expect(h, "PRAGMA busy_timeout", "5000");
            REQUIRE(!bsq_close(h, OUT(e)));
            _exit(0);
        }
    }
    char signal;
    for (int i = 0; i < peers; ++i) REQUIRE(read(ready[0], &signal, 1) == 1);
    for (int i = 0; i < peers; ++i) REQUIRE(write(start[1], "s", 1) == 1);
    for (int i = 0; i < peers; ++i) {
        int status;
        REQUIRE(wait(&status) > 0 && WIFEXITED(status) && WEXITSTATUS(status) == 0);
    }
    close(start[0]);
    close(start[1]);
    close(ready[0]);
    close(ready[1]);
}

// Another process converts the file to WAL while a session that leaves the mode
// alone is being set up.
static int convert(void *ctx, int action, const char *name, const char *arg,
                   const char *schema, const char *source) {
    static int converted;
    if (action != SQLITE_PRAGMA || strcmp(name, "synchronous") || converted++) return SQLITE_OK;
    sqlite3 *other;
    REQUIRE(sqlite3_open("converted.db", &other) == SQLITE_OK);
    expect((uint64_t)(uintptr_t)other, "PRAGMA journal_mode=WAL", "wal");
    REQUIRE(sqlite3_exec(other, "INSERT INTO t VALUES(8)", NULL, NULL, NULL) == SQLITE_OK);
    *(sqlite3 **)ctx = other;
    return SQLITE_OK;
}

static sqlite3 *converter;
static int install_convert(sqlite3 *db, char **error, const sqlite3_api_routines *api) {
    return sqlite3_set_authorizer(db, converter ? NULL : convert, &converter);
}

static void converted_meanwhile(void) {
    Error e = {0};
    uint64_t h = bsq_open_options(BYTES("converted.db"), 0, 0, 2, 0, 0, OUT(e));
    REQUIRE(h && !bsq_exec(h, BYTES("CREATE TABLE t(id)"), OUT(e)));
    expect(h, "PRAGMA journal_mode", "delete");
    REQUIRE(!bsq_close(h, OUT(e)));
    REQUIRE(sqlite3_auto_extension((void (*)(void))install_convert) == SQLITE_OK);
    h = bsq_open_options(BYTES("converted.db"), 0, 0, 2, 0, 0, OUT(e));
    sqlite3_reset_auto_extension();
    REQUIRE(converter);
    if (!h) fprintf(stderr, "%s\n", (const char *)e + sizeof(uint32_t));
    REQUIRE(h && !bsq_error_code(OUT(e)));
    expect(h, "PRAGMA journal_mode", "wal");
    expect(h, "PRAGMA synchronous", "2");
    expect(h, "SELECT id FROM t", "8");
    REQUIRE(!bsq_exec(h, BYTES("INSERT INTO t VALUES(9)"), OUT(e)));
    expect((uint64_t)(uintptr_t)converter, "SELECT sum(id) FROM t", "17");
    REQUIRE(!bsq_close(h, OUT(e)));
    REQUIRE(sqlite3_close(converter) == SQLITE_OK);
}

static void invalid_options(uint32_t mode, uint32_t wal, uint32_t sync, uint32_t ms) {
    Error e = {0};
    REQUIRE(!bsq_open_options(BYTES("invalid.db"), mode, wal, sync, 1, ms, OUT(e)));
    REQUIRE(bsq_error_code(OUT(e)) == 0x800003e9u);
    REQUIRE(access("invalid.db", F_OK) != 0);
}

static void reject_part(const uint8_t *path, size_t len, uint32_t code) {
    Error e = {0};
    REQUIRE(!bsq_open(path, len, 2, OUT(e)));
    REQUIRE(bsq_error_code(OUT(e)) == code);
}

static void disposable_only(void) {
    Error e = {0};
    uint64_t live = bsq_open_options(BYTES("live.db"), 0, 0, 2, 1, 0, OUT(e));
    REQUIRE(live && !bsq_exec(live, BYTES("CREATE TABLE t(id)"), OUT(e)));
    REQUIRE(!bsq_close(live, OUT(e)));
    const uint8_t truncated[] = "live.db\0.part";
    reject_part(truncated, sizeof truncated - 1, 0x800003e9u);
    REQUIRE(!symlink("live.db", "redirect.part"));
    reject_part(BYTES("redirect.part"), SQLITE_CANTOPEN_SYMLINK);
    REQUIRE(!link("live.db", "alias.part"));
    reject_part(BYTES("alias.part"), 0x800003e9u);
    reject_part(BYTES("live.db"), 0x800003e9u);
}

int main(void) {
    alarm(15);
    first_opens();
    converted_meanwhile();
    disposable_only();
    Error memory = {0};
    REQUIRE(!bsq_open(BYTES(":memory:"), 0, OUT(memory)));
    REQUIRE(bsq_error_code(OUT(memory)) == 0x800003f1u);
    invalid_options(0, 0, 0, 0);
    invalid_options(0, 1, 2, UINT32_MAX);
    invalid_options(1, 1, 2, 0);

    Error e = {0};
    uint64_t part = bsq_open(BYTES("build.part"), 2, OUT(e));
    expect(part, "PRAGMA journal_mode", "off");
    expect(part, "PRAGMA synchronous", "0");
    REQUIRE(!bsq_close(part, OUT(e)));

    uint64_t owner = bsq_open_options(BYTES("locked.db"), 0, 0, 3, 0, 0, OUT(e));
    expect(owner, "PRAGMA journal_mode", "delete");
    expect(owner, "PRAGMA synchronous", "3");
    expect(owner, "PRAGMA busy_timeout", "0");
    REQUIRE(!bsq_exec(owner, BYTES("CREATE TABLE t(id); BEGIN EXCLUSIVE"), OUT(e)));
    Error busy = {0};
    struct timespec start, end;
    REQUIRE(!clock_gettime(CLOCK_MONOTONIC, &start));
    REQUIRE(!bsq_open_options(BYTES("locked.db"), 0, 1, 2, 1, 50, OUT(busy)));
    REQUIRE(!clock_gettime(CLOCK_MONOTONIC, &end));
    double elapsed = (difftime(end.tv_sec, start.tv_sec) + (end.tv_nsec - start.tv_nsec) * 1e-9) * 1e3;
    REQUIRE(bsq_error_primary(OUT(busy)) == SQLITE_BUSY);
    REQUIRE(elapsed >= 45 && elapsed < 1000);
    REQUIRE(!bsq_exec(owner, BYTES("ROLLBACK"), OUT(e)));
    REQUIRE(!bsq_close(owner, OUT(e)));

    REQUIRE(sqlite3_auto_extension((void (*)(void))install) == SQLITE_OK);
    const char *faults[] = {"foreign_keys", "synchronous", "busy_timeout"};
    for (int i = 0; i < 3; ++i) {
        Error fault = {0};
        ignored = faults[i];
        REQUIRE(!bsq_open_options(BYTES("locked.db"), 0, 1, 1, 1, 37, OUT(fault)));
        REQUIRE(bsq_error_code(OUT(fault)) == 0x800003f1u);
    }
    sqlite3_reset_auto_extension();
    uint64_t db = bsq_open(BYTES("locked.db"), 0, OUT(e));
    expect(db, "PRAGMA journal_mode", "wal");
    expect(db, "PRAGMA synchronous", "2");
    expect(db, "PRAGMA busy_timeout", "5000");
    REQUIRE(!bsq_exec(db, BYTES("CREATE TABLE p(id PRIMARY KEY); CREATE TABLE c(id REFERENCES p)"), OUT(e)));
    REQUIRE(bsq_exec(db, BYTES("INSERT INTO c VALUES(1)"), OUT(e)) == SQLITE_CONSTRAINT_FOREIGNKEY);
    uint64_t reader = bsq_open(BYTES("locked.db"), 1, OUT(e));
    expect(reader, "PRAGMA journal_mode", "wal");
    expect(reader, "PRAGMA query_only", "1");
    REQUIRE(!bsq_close(reader, OUT(e)));
    REQUIRE(!bsq_close(db, OUT(e)));
    printf("Session checks passed, 50 ms contention budget took %.2f ms\n", elapsed);
}
