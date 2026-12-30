#include "db_flat.c"
#include <errno.h>
#include <unistd.h>

#define REQUIRE(x) do { if (!(x)) { fprintf(stderr, "line %d: %s failed\n", __LINE__, #x); exit(1); } } while (0)
#define BYTES(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), sizeof(e)
typedef uint8_t Error[BSQ_ERROR_SIZE];

static void absent(const char *path) {
    struct stat st;
    REQUIRE(lstat(path, &st) == -1 && errno == ENOENT);
}

static void seed_rollback(const char *path) {
    sqlite3 *db = NULL;
    REQUIRE(sqlite3_open(path, &db) == SQLITE_OK);
    REQUIRE(sqlite3_exec(db, "CREATE TABLE t(n)", NULL, NULL, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_close(db) == SQLITE_OK);
}

static void expect_value(const char *path, uint32_t mode, int value) {
    Error e = {0};
    uint64_t h = bsq_open(BYTES(path), mode, OUT(e));
    REQUIRE(h && sqlite3_db_readonly((sqlite3 *)(uintptr_t)h, "main") == 1);
    uint64_t s = bsq_prepare(h, BYTES("SELECT n FROM t"), OUT(e));
    REQUIRE(s && bsq_step(s, OUT(e)) == SQLITE_ROW);
    REQUIRE(bsq_column_i64(s, 0, OUT(e)) == value);
    REQUIRE(!bsq_error_code(OUT(e)));
    REQUIRE(bsq_step(s, OUT(e)) == SQLITE_DONE && !bsq_finalize(s, OUT(e)));
    REQUIRE(!bsq_close(h, OUT(e)));
}

// Rejected handles never reach the caller. Observe cleanup inside SQLite.
static int closes;
static int count_close(unsigned event, void *ctx, void *db, void *unused) {
    (void)ctx; (void)db; (void)unused;
    if (event == SQLITE_TRACE_CLOSE) ++closes;
    return 0;
}

static int trace_close(sqlite3 *db, char **error, const sqlite3_api_routines *api) {
    (void)error; (void)api;
    return sqlite3_trace_v2(db, SQLITE_TRACE_CLOSE, count_close, NULL);
}

static void reject_writable(const char *path) {
    closes = 0;
    REQUIRE(sqlite3_auto_extension((void (*)(void))trace_close) == SQLITE_OK);
    // No WAL assignment to mask a silently downgraded open.
    Error create = {0}, existing = {0};
    REQUIRE(!bsq_open_options(BYTES(path), BSQ_CREATE, 0, 2, 1, 0, OUT(create)));
    REQUIRE(bsq_error_code(OUT(create)) == 0x800003f1u);
    REQUIRE(closes == 1);
    REQUIRE(!bsq_open(BYTES(path), BSQ_EXISTING_RW, OUT(existing)));
    REQUIRE(bsq_error_code(OUT(existing)) == 0x800003f1u);
    REQUIRE(closes == 2);
    sqlite3_reset_auto_extension();
}

// Make SQLite grant only read access even on builders running as root.
static sqlite3_vfs *native;
static int protected_file;
static int downgrade(sqlite3_vfs *vfs, const char *name, sqlite3_file *file, int flags, int *out) {
    (void)vfs;
    if (flags & protected_file) {
        flags &= ~(SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE);
        flags |= SQLITE_OPEN_READONLY;
    }
    return native->xOpen(native, name, file, flags, out);
}

static void read_only_fallback(void) {
    const char *path = "protected.db";
    seed_rollback(path);
    native = sqlite3_vfs_find(NULL);
    REQUIRE(native);
    sqlite3_vfs vfs = *native;
    vfs.zName = "downgrade";
    vfs.xOpen = downgrade;
    protected_file = SQLITE_OPEN_MAIN_DB;
    REQUIRE(sqlite3_vfs_register(&vfs, 1) == SQLITE_OK);
    sqlite3 *control = NULL;
    REQUIRE(sqlite3_open_v2(path, &control, SQLITE_OPEN_READWRITE, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_db_readonly(control, "main") == 1);
    REQUIRE(sqlite3_close(control) == SQLITE_OK);

    reject_writable(path);
    // Reject before attempting to convert the protected file to WAL.
    Error wal = {0};
    REQUIRE(!bsq_open(BYTES(path), BSQ_CREATE, OUT(wal)));
    REQUIRE(bsq_error_code(OUT(wal)) == 0x800003f1u);
    REQUIRE(sqlite3_vfs_unregister(&vfs) == SQLITE_OK);

    // The WAL can independently fall back to read-only. Keep a connection
    // open so SQLite cannot checkpoint and remove it between opens.
    path = "sidecar.db";
    sqlite3 *owner = NULL;
    REQUIRE(sqlite3_open(path, &owner) == SQLITE_OK);
    REQUIRE(sqlite3_exec(owner, "PRAGMA journal_mode=WAL; CREATE TABLE t(n); INSERT INTO t VALUES(7)",
                         NULL, NULL, NULL) == SQLITE_OK);
    protected_file = SQLITE_OPEN_WAL;
    REQUIRE(sqlite3_vfs_register(&vfs, 1) == SQLITE_OK);
    REQUIRE(sqlite3_open_v2(path, &control, SQLITE_OPEN_READWRITE, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_exec(control, "INSERT INTO t VALUES(8)", NULL, NULL, NULL) == SQLITE_READONLY);
    REQUIRE(sqlite3_db_readonly(control, "main") == 0);
    REQUIRE(sqlite3_close(control) == SQLITE_OK);
    reject_writable(path);
    expect_value(path, BSQ_LIVE_RO, 7);
    REQUIRE(sqlite3_vfs_unregister(&vfs) == SQLITE_OK);

    // Writer contention is transient. Opening a writable reader must still
    // succeed without waiting for the other transaction to finish.
    REQUIRE(sqlite3_exec(owner, "BEGIN IMMEDIATE", NULL, NULL, NULL) == SQLITE_OK);
    Error e = {0};
    uint64_t peer = bsq_open_options(BYTES(path), BSQ_EXISTING_RW, 0, 2, 1, 0, OUT(e));
    REQUIRE(peer && !bsq_error_code(OUT(e)));
    REQUIRE(sqlite3_exec(owner, "ROLLBACK", NULL, NULL, NULL) == SQLITE_OK);
    REQUIRE(!bsq_exec(peer, BYTES("INSERT INTO t VALUES(9)"), OUT(e)));
    REQUIRE(!bsq_close(peer, OUT(e)));
    REQUIRE(sqlite3_close(owner) == SQLITE_OK);
}

static void rollback_permissions(void) {
    const char *path = "locked/data.db";
    REQUIRE(!mkdir("locked", 0700));
    seed_rollback(path);
    REQUIRE(!symlink(path, "rollback.db"));
    REQUIRE(!chmod("locked", 0500));
    absent("locked/data.db-journal");

    // Main is writable. Only the first write exposes the missing permission.
    sqlite3 *control = NULL;
    REQUIRE(sqlite3_open_v2(path, &control, SQLITE_OPEN_READWRITE | SQLITE_OPEN_EXRESCODE, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_db_readonly(control, "main") == 0);
    REQUIRE(sqlite3_exec(control, "INSERT INTO t VALUES(1)", NULL, NULL, NULL) == SQLITE_READONLY_DIRECTORY);
    REQUIRE(sqlite3_close(control) == SQLITE_OK);

    reject_writable("rollback.db");
    absent("locked/data.db-journal");
    REQUIRE(!chmod("locked", 0700));

    // A stale, empty journal can itself be read-only in a writable directory.
    FILE *journal = fopen("locked/data.db-journal", "wb");
    REQUIRE(journal && !fclose(journal));
    REQUIRE(!chmod("locked/data.db-journal", 0400));
    reject_writable(path);
    REQUIRE(!unlink("locked/data.db-journal"));

    // access() reports ENOENT for a dangling link, but SQLite opens the
    // journal with O_NOFOLLOW and cannot create it at this name.
    REQUIRE(!symlink("missing", "locked/data.db-journal"));
    REQUIRE(sqlite3_open_v2(path, &control, SQLITE_OPEN_READWRITE, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_db_readonly(control, "main") == 0);
    REQUIRE(sqlite3_exec(control, "INSERT INTO t VALUES(1)", NULL, NULL, NULL) == SQLITE_CANTOPEN);
    REQUIRE(sqlite3_close(control) == SQLITE_OK);
    reject_writable(path);
    absent("locked/missing");
    // Even a writable target cannot be opened through this link.
    journal = fopen("locked/missing", "wb");
    REQUIRE(journal && !fclose(journal));
    reject_writable(path);
    REQUIRE(!unlink("locked/data.db-journal"));
    REQUIRE(!rename("locked/missing", "locked/data.db-journal"));

    Error e = {0};
    uint64_t writer = bsq_open(BYTES("rollback.db"), BSQ_EXISTING_RW, OUT(e));
    REQUIRE(writer && !bsq_exec(writer, BYTES("INSERT INTO t VALUES(2)"), OUT(e)));
    REQUIRE(!bsq_close(writer, OUT(e)));
    expect_value(path, BSQ_LIVE_RO, 2);
}

static void deferred_read_only(void) {
    const char *path = "format.db";
    seed_rollback(path);
    Error e = {0};
    uint64_t creator = bsq_open_options(BYTES(path), BSQ_CREATE, 0, 2, 1, 0, OUT(e));
    REQUIRE(creator && !bsq_exec(creator, BYTES("INSERT INTO t VALUES(1)"), OUT(e)));
    REQUIRE(!bsq_close(creator, OUT(e)));
    uint64_t writer = bsq_open(BYTES(path), BSQ_EXISTING_RW, OUT(e));
    REQUIRE(writer && !bsq_exec(writer, BYTES("UPDATE t SET n=2"), OUT(e)));
    REQUIRE(!bsq_close(writer, OUT(e)));

    // Only advance the write format. SQLite learns this file is read-only
    // when reading page one, after the VFS granted read/write access.
    FILE *file = fopen(path, "r+b");
    REQUIRE(file && !fseek(file, 18, SEEK_SET));
    REQUIRE(fgetc(file) == 1 && fgetc(file) == 1);
    REQUIRE(!fseek(file, 18, SEEK_SET) && fputc(3, file) == 3 && !fclose(file));
    sqlite3 *control = NULL;
    REQUIRE(sqlite3_open_v2(path, &control, SQLITE_OPEN_READWRITE, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_db_readonly(control, "main") == 0);
    REQUIRE(sqlite3_exec(control, "SELECT n FROM t", NULL, NULL, NULL) == SQLITE_OK);
    REQUIRE(sqlite3_db_readonly(control, "main") == 1);
    REQUIRE(sqlite3_close(control) == SQLITE_OK);
    reject_writable(path);
    expect_value(path, BSQ_LIVE_RO, 2);
    expect_value(path, BSQ_IMMUTABLE, 2);
}

static void invalid_opens(void) {
    const uint8_t truncated[] = "invalid.db\0ignored";
    const uint32_t modes[] = {BSQ_CREATE, BSQ_EXISTING_RW, BSQ_LIVE_RO, BSQ_IMMUTABLE};
    for (size_t i = 0; i < sizeof modes / sizeof *modes; ++i) {
        Error nul = {0};
        REQUIRE(!bsq_open(truncated, sizeof truncated - 1, modes[i], OUT(nul)));
        REQUIRE(bsq_error_code(OUT(nul)) == 0x800003e9u);
        if (modes[i] == BSQ_CREATE) continue;
        Error wal = {0}, missing = {0};
        REQUIRE(!bsq_open_options(BYTES("invalid.db"), modes[i], 1, 2, 1, 0, OUT(wal)));
        REQUIRE(bsq_error_code(OUT(wal)) == 0x800003e9u);
        REQUIRE(!bsq_open(BYTES("invalid.db"), modes[i], OUT(missing)));
        REQUIRE(bsq_error_primary(OUT(missing)) == SQLITE_CANTOPEN);
    }
    Error unknown = {0};
    REQUIRE(!bsq_open(BYTES("invalid.db"), UINT32_MAX, OUT(unknown)));
    REQUIRE(bsq_error_code(OUT(unknown)) == 0x800003e9u);
    Error memory = {0};
    REQUIRE(!bsq_open(BYTES(":memory:"), BSQ_EXISTING_RW, OUT(memory)));
    REQUIRE(bsq_error_code(OUT(memory)) == 0x800003f1u);
    absent("invalid.db");
}

static void reject_snapshot(const char *path) {
    Error e = {0};
    REQUIRE(!bsq_open(BYTES(path), BSQ_IMMUTABLE, OUT(e)));
    REQUIRE(bsq_error_code(OUT(e)) == 0x800003f1u);
}

// Cleaning "via/.." before following the link would pick another valid database.
#define NAME "file:literal %2F ?mode=memory#雪.db"
static void literal_paths(void) {
    REQUIRE(!mkdir("target", 0700) && !mkdir("target/nested", 0700));
    REQUIRE(!symlink("target/nested", "via"));
    REQUIRE(!symlink("target/" NAME, "alias.db"));
    Error e = {0};
    uint64_t decoy = bsq_open(BYTES(NAME), BSQ_CREATE, OUT(e));
    REQUIRE(decoy && !bsq_exec(decoy, BYTES("CREATE TABLE t(n); INSERT INTO t VALUES(71)"), OUT(e)));
    REQUIRE(!bsq_close(decoy, OUT(e)) && !access(NAME, F_OK));

    uint64_t creator = bsq_open(BYTES("via/../" NAME), BSQ_CREATE, OUT(e));
    REQUIRE(creator && !bsq_exec(creator, BYTES("CREATE TABLE t(n); INSERT INTO t VALUES(17)"), OUT(e)));
    REQUIRE(!bsq_close(creator, OUT(e)) && !access("target/" NAME, F_OK));
    uint64_t writer = bsq_open(BYTES("via/../" NAME), BSQ_EXISTING_RW, OUT(e));
    REQUIRE(writer && !bsq_exec(writer, BYTES("UPDATE t SET n=19"), OUT(e)));
    REQUIRE(!access("target/" NAME "-wal", F_OK));
    expect_value("alias.db", BSQ_LIVE_RO, 19);
    // The alias has no sidecars of its own. Immutable would silently read 17.
    absent("alias.db-wal");
    reject_snapshot("alias.db");
    REQUIRE(!bsq_close(writer, OUT(e)));

    absent("target/" NAME "-wal");
    absent("target/" NAME "-shm");
    expect_value("alias.db", BSQ_IMMUTABLE, 19);
    expect_value("via/../" NAME, BSQ_IMMUTABLE, 19);
    expect_value(NAME, BSQ_IMMUTABLE, 71);
    absent("target/" NAME "-wal");
    absent("target/" NAME "-shm");

    // An error looking up the WAL (ELOOP) cannot establish its absence.
    REQUIRE(!symlink(NAME "-wal", NAME "-wal"));
    reject_snapshot(NAME);
}

int main(void) {
    // A literal "file:" prefix must stay a filename even under this setting.
    REQUIRE(sqlite3_config(SQLITE_CONFIG_URI, 1) == SQLITE_OK);
    read_only_fallback();
    rollback_permissions();
    deferred_read_only();
    invalid_opens();
    literal_paths();
    puts("Rollback directory, main file, WAL and deferred read-only fallback, contention, invalid opens, literal paths and symlinks passed");
}
