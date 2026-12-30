// Compile with the fork's actual bridge and instrument the amalgamation too.
#include "db_flat.c"
#include <pthread.h>

#if !__has_feature(thread_sanitizer)
#error F2 requires ThreadSanitizer
#endif

#define REQUIRE(x) do { if (!(x)) { fprintf(stderr, "line %d: %s failed\n", __LINE__, #x); abort(); } } while (0)
#define BYTES(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
typedef uint8_t Error[BSQ_ERROR_SIZE];
enum { workers = 8, rounds = 250 };

// macOS lacks pthread_barrier_t. Synchronize both cold opens and work on live handles.
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t ready = PTHREAD_COND_INITIALIZER;
static int opening, live;

static void rendezvous(int *waiting) {
    REQUIRE(!pthread_mutex_lock(&lock));
    if (++*waiting == workers) REQUIRE(!pthread_cond_broadcast(&ready));
    while (*waiting < workers) REQUIRE(!pthread_cond_wait(&ready, &lock));
    REQUIRE(!pthread_mutex_unlock(&lock));
}

static int matches(const Error e, uint32_t code, const char *message) {
    return bsq_error_code(e, BSQ_ERROR_SIZE) == code &&
           !strcmp((const char *)e + sizeof(uint32_t), message);
}

static void *worker(void *arg) {
    int id = *(int *)arg;
    Error ok = {0};
    rendezvous(&opening);
    uint64_t db = bsq_open(BYTES("shared.db"), 0, OUT(ok));
    REQUIRE(db && sqlite3_db_mutex((sqlite3 *)(uintptr_t)db));
    char sql[128], expected[128], source[32], dest[32];
    snprintf(source, sizeof source, "input%d", id);
    snprintf(dest, sizeof dest, "output%d", id);
    FILE *f = fopen(source, "wb");
    REQUIRE(f);
    for (int i = 0; i < 32768; i++) REQUIRE(fputc(id, f) == id);
    REQUIRE(!fclose(f));
    rendezvous(&live);
    REQUIRE(bsq_clone(BYTES(source), BYTES(dest), 1, OUT(ok)) == 1);
    f = fopen(dest, "rb");
    REQUIRE(f);
    for (int i = 0; i < 32768; i++) REQUIRE(fgetc(f) == id);
    REQUIRE(!fclose(f));

    for (int i = 0; i < rounds; i++) {
        Error opened = {0}, prepared = {0}, executed = {0}, stepped = {0}, cleanup = {0};
        const int junk = (id + i) % 2;
        const char *path = junk ? source : "absent.db";
        REQUIRE(!bsq_open(BYTES(path), 1, OUT(opened)));
        snprintf(sql, sizeof sql, "SELECT * FROM missing_%d_%d", id, i);
        REQUIRE(!bsq_prepare(db, BYTES(sql), OUT(prepared)));
        snprintf(sql, sizeof sql, "SELECT bad_%d_%d", id, i);
        REQUIRE(bsq_exec(db, BYTES(sql), OUT(executed)) == SQLITE_ERROR);

        snprintf(sql, sizeof sql, "SELECT %d", id * rounds + i);
        uint64_t s = bsq_prepare(db, BYTES(sql), OUT(ok));
        REQUIRE(s && bsq_step(s, OUT(ok)) == SQLITE_ROW);
        REQUIRE(bsq_column_i64(s, 0, OUT(ok)) == id * rounds + i);
        REQUIRE(bsq_step(s, OUT(ok)) == SQLITE_DONE);
        REQUIRE(!bsq_finalize(s, OUT(ok)));

        s = bsq_prepare(db, BYTES("INSERT INTO t VALUES(1)"), OUT(ok));
        REQUIRE(s && bsq_step(s, OUT(stepped)) == SQLITE_CONSTRAINT_UNIQUE);
        REQUIRE(bsq_finalize(s, OUT(cleanup)) == SQLITE_CONSTRAINT_UNIQUE);
        REQUIRE(!bsq_exec(db, BYTES("SELECT 1"), OUT(ok)));

        // Inspect earlier results only after other errors and successful cleanup.
        if (junk) REQUIRE(matches(opened, SQLITE_NOTADB, "file is not a database"));
        else REQUIRE(matches(opened, SQLITE_CANTOPEN, "unable to open database file"));
        snprintf(expected, sizeof expected, "no such table: missing_%d_%d", id, i);
        REQUIRE(matches(prepared, SQLITE_ERROR, expected));
        snprintf(expected, sizeof expected, "no such column: bad_%d_%d", id, i);
        REQUIRE(matches(executed, SQLITE_ERROR, expected));
        REQUIRE(matches(cleanup, SQLITE_CONSTRAINT_UNIQUE, "UNIQUE constraint failed: t.k"));
        REQUIRE(matches(stepped, SQLITE_CONSTRAINT_UNIQUE, "UNIQUE constraint failed: t.k"));
        REQUIRE(!bsq_error_code(OUT(ok)));
    }
    REQUIRE(!bsq_close(db, OUT(ok)));
    return NULL;
}

int main(void) {
    REQUIRE(sqlite3_threadsafe() == 1);
    Error e = {0};
    uint64_t db = bsq_open(BYTES("shared.db"), 0, OUT(e));
    REQUIRE(db && !bsq_exec(db, BYTES("CREATE TABLE t(k UNIQUE); INSERT INTO t VALUES(1)"), OUT(e)));
    REQUIRE(!bsq_close(db, OUT(e)));

    // Negative control: deliberately reuse one output, which must invalidate the old result.
    REQUIRE(!bsq_open(BYTES("absent.db"), 1, OUT(e)));
    REQUIRE(matches(e, SQLITE_CANTOPEN, "unable to open database file"));
    REQUIRE(!bsq_open(NULL, 0, 0, OUT(e)));
    REQUIRE(!matches(e, SQLITE_CANTOPEN, "unable to open database file"));
    REQUIRE(matches(e, BSQ_BAD_ARG, "bad path or mode"));

    pthread_t threads[workers];
    int ids[workers];
    for (int i = 0; i < workers; i++) {
        ids[i] = i;
        REQUIRE(!pthread_create(&threads[i], NULL, worker, &ids[i]));
    }
    for (int i = 0; i < workers; i++) REQUIRE(!pthread_join(threads[i], NULL));
    printf("ThreadSanitizer: %d connections x %d rounds passed\n", workers, rounds);
}
