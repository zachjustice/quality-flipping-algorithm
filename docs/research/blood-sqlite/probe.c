// Run in a fresh temporary directory with the v58 schema on stdin.
// Include the pinned wrapper implementation to exercise its actual ABI and options.
#include "db_flat.c"

static void check(uint32_t rc) {
    if (rc) {
        fprintf(stderr, "wrapper error %u: %s\n", rc, last_text);
        exit(1);
    }
}

static void script(uint64_t db, const char *sql) {
    check(bsq_exec(db, (const uint8_t *)sql, strlen(sql)));
}

static uint64_t prepare(uint64_t db, const char *sql) {
    uint64_t stmt = bsq_prepare(db, (const uint8_t *)sql, strlen(sql));
    if (!stmt) check(bsq_last_code());
    return stmt;
}

static int64_t scalar(uint64_t db, const char *sql) {
    uint64_t stmt = prepare(db, sql);
    if (bsq_step(stmt) != SQLITE_ROW) exit(2);
    int64_t result = bsq_column_i64(stmt, 0);
    if (bsq_step(stmt) != SQLITE_DONE) exit(2);
    check(bsq_finalize(stmt));
    return result;
}

static void violation(uint64_t db, const char *sql) {
    uint64_t stmt = prepare(db, sql);
    uint32_t rc = bsq_step(stmt);
    int ext = sqlite3_extended_errcode((sqlite3 *)(uintptr_t)db);
    printf("step=%u native extended=%d finalize=%u\n", rc, ext, bsq_finalize(stmt));
}

int main(void) {
    static char schema[1024 * 1024];
    size_t n = fread(schema, 1, sizeof schema, stdin);
    if (!n || n == sizeof schema || ferror(stdin)) return 2;
    uint64_t db = bsq_open((const uint8_t *)"test.db", 7, 0);
    if (!db) check(bsq_last_code());
    printf("SQLite %s threadsafe=%d\n", sqlite3_libversion(), sqlite3_threadsafe());
    printf("foreign_keys=%lld synchronous=%lld busy_timeout=%lld\n",
           (long long)scalar(db, "PRAGMA foreign_keys"),
           (long long)scalar(db, "PRAGMA synchronous"),
           (long long)scalar(db, "PRAGMA busy_timeout"));
    script(db, "PRAGMA foreign_keys=ON");
    script(db, schema);
    printf("expression index count=%lld\n", (long long)scalar(db,
           "SELECT count(*) FROM sqlite_master WHERE name='offers_character_item_last_move'"));
    script(db, "CREATE TABLE p(id INTEGER PRIMARY KEY, k TEXT UNIQUE);"
               "CREATE TABLE c(id REFERENCES p); INSERT INTO p VALUES(1,'x')");
    violation(db, "INSERT INTO p VALUES(2,'x')");
    violation(db, "INSERT INTO c VALUES(2)");
    printf("prepare with trailing statement yields %lld\n",
           (long long)scalar(db, "SELECT 7; SELECT 8"));
    uint64_t stmt = prepare(db, "VACUUM INTO ?");
    check(bsq_bind_text(stmt, 1, (const uint8_t *)"copy.db", 7));
    if (bsq_step(stmt) != SQLITE_DONE) return 2;
    check(bsq_finalize(stmt));
    script(db, "ATTACH DATABASE 'copy.db' AS src; CREATE TEMP TABLE ids(id);"
               "INSERT INTO temp.ids SELECT id FROM src.p; DETACH DATABASE src");
    printf("copied id=%lld\n", (long long)scalar(db, "SELECT id FROM temp.ids"));
    check(bsq_close(db));
}
