// Use the fork's bridge, including its private snapshot layout.
#include "db_flat.c"

#define REQUIRE(x) do { if (!(x)) { fprintf(stderr, "line %d: %s failed\n", __LINE__, #x); exit(1); } } while (0)
#define BYTES(s) (const uint8_t *)(s), strlen(s)
#define OUT(e) (e), BSQ_ERROR_SIZE
typedef uint8_t Error[BSQ_ERROR_SIZE];

static void expect(const Error e, unsigned primary, unsigned extended, const char *text) {
    REQUIRE(bsq_error_primary(OUT(e)) == primary);
    REQUIRE(bsq_error_code(OUT(e)) == extended);
    REQUIRE(!strcmp((const char *)e + sizeof(uint32_t), text));
}

static void constraint(uint64_t db, const char *sql, unsigned code, const char *message) {
    Error exec = {0}, step = {0}, reset = {0}, final = {0}, other = {0};
    REQUIRE(bsq_exec(db, BYTES(sql), OUT(exec)) == code);
    uint64_t s = bsq_prepare(db, BYTES(sql), OUT(other));
    REQUIRE(s && bsq_step(s, OUT(step)) == code);
    // A different operation overwrites the connection's diagnostic before cleanup.
    REQUIRE(bsq_exec(db, BYTES("SELECT missing"), OUT(other)) == SQLITE_ERROR);
    REQUIRE(bsq_reset(s, OUT(reset)) == code);
    REQUIRE(bsq_step(s, OUT(other)) == code);
    REQUIRE(bsq_exec(db, BYTES("SELECT 1"), OUT(other)) == SQLITE_OK);
    REQUIRE(bsq_finalize(s, OUT(final)) == code);
    expect(exec, 19, code, message);
    expect(step, 19, code, message);
    expect(reset, 19, code, message);
    expect(final, 19, code, message);
}

int main(void) {
    Error e = {0}, original = {0};
    uint64_t db = bsq_open(BYTES("errors.db"), 0, OUT(e));
    REQUIRE(db);
    const char *setup =
        "PRAGMA foreign_keys=ON;"
        "CREATE TABLE t(k INTEGER PRIMARY KEY, v UNIQUE CHECK(v>0), parent REFERENCES t(k));"
        "INSERT INTO t VALUES(1,1,NULL);"
        "CREATE TRIGGER deny BEFORE INSERT ON t WHEN new.k=3 BEGIN SELECT RAISE(ABORT,'denied'); END;";
    REQUIRE(!bsq_exec(db, BYTES(setup), OUT(e)));
    constraint(db, "INSERT INTO t VALUES(2,1,NULL)", 2067, "UNIQUE constraint failed: t.v");
    constraint(db, "INSERT INTO t VALUES(2,2,9)", 787, "FOREIGN KEY constraint failed");
    constraint(db, "INSERT INTO t VALUES(1,2,NULL)", 1555, "UNIQUE constraint failed: t.k");
    constraint(db, "INSERT INTO t VALUES(2,0,NULL)", 275, "CHECK constraint failed: v>0");
    constraint(db, "INSERT INTO t VALUES(3,2,NULL)", 1811, "denied");

    REQUIRE(!bsq_exec(db, BYTES("BEGIN"), OUT(e)));
    REQUIRE(bsq_exec(db, BYTES("INSERT OR ROLLBACK INTO t VALUES(2,1,NULL)"), OUT(original)) == 2067);
    REQUIRE(bsq_exec(db, BYTES("ROLLBACK"), OUT(e)) == SQLITE_ERROR);
    expect(original, 19, 2067, "UNIQUE constraint failed: t.v");
    REQUIRE(!bsq_prepare(db, BYTES("-- empty"), OUT(e)));
    REQUIRE(bsq_error_primary(OUT(e)) == 0);
    REQUIRE(bsq_error_code(OUT(e)) == UINT32_C(0x800003eb)); // bit 31 and local ID 1003

    uint64_t peer = bsq_open(BYTES("errors.db"), 0, OUT(e));
    REQUIRE(peer);
    REQUIRE(!bsq_exec(db, BYTES("BEGIN; SELECT * FROM t"), OUT(e)));
    REQUIRE(!bsq_exec(peer, BYTES("UPDATE t SET v=4"), OUT(e)));
    REQUIRE(bsq_exec(db, BYTES("UPDATE t SET v=5"), OUT(original)) == 517);
    REQUIRE(!bsq_exec(db, BYTES("ROLLBACK"), OUT(e)));
    expect(original, 5, 517, "database is locked");
    uint64_t reader = bsq_prepare(db, BYTES("SELECT * FROM t"), OUT(e));
    REQUIRE(reader && bsq_step(reader, OUT(e)) == SQLITE_ROW);
    REQUIRE(bsq_exec(db, BYTES("DROP TABLE t"), OUT(original)) == 6);
    REQUIRE(!bsq_finalize(reader, OUT(e)));
    expect(original, 6, 6, "database table is locked");
    REQUIRE(!bsq_close(peer, OUT(e)));
    REQUIRE(!bsq_close(db, OUT(e)));
    puts("Five constraint kinds, cleanup, wrapper, BUSY_SNAPSHOT and LOCKED passed");
}
