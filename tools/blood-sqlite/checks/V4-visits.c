// Runs the queries that a traced client wrote down (perf/compare/release.go) and
// prints what SQLite did for each: rows returned, rows visited in all loops of
// its plan, sorts, automatic indexes and bytes spilled to temporary files.
// Neither driver can ask for this. It is the SQLite of the library with
// SQLITE_ENABLE_STMT_SCANSTATUS, which only counts, and V4 checks that both
// drivers use the same plans.
//
//   V4-visits DATABASE < QUERIES
//
// QUERIES repeats: a line with the length of the text and the number of
// arguments, the text, a newline, then a line for each argument: i INTEGER,
// f REAL, n, or t LENGTH followed by a line with the text.
#include "db_sqlite.c"
#include <stdio.h>
#include <stdlib.h>

static void check(int ok, const char *what, sqlite3 *db) {
  if (ok) return;
  fprintf(stderr, "V4-visits: %s: %s\n", what, db ? sqlite3_errmsg(db) : "bad input");
  exit(1);
}

static char *text(int n) {
  char *s = malloc((size_t)n + 1);
  check(s && fread(s, 1, (size_t)n, stdin) == (size_t)n && getchar() == '\n', "text", 0);
  s[n] = 0;
  return s;
}

int main(int argc, char **argv) {
  sqlite3 *db = 0;
  check(argc == 2, "usage", 0);
  check(sqlite3_open_v2(argv[1], &db, SQLITE_OPEN_READWRITE, 0) == SQLITE_OK, "open", db);
  check(sqlite3_db_config(db, SQLITE_DBCONFIG_STMT_SCANSTATUS, 1, (int *)0) == SQLITE_OK, "scanstatus", db);
  int length, count;
  while (scanf("%d %d", &length, &count) == 2) {
    check(length > 0 && count >= 0 && getchar() == '\n', "header", 0);
    char *sql = text(length);
    sqlite3_stmt *stmt = 0;
    check(sqlite3_prepare_v2(db, sql, length, &stmt, 0) == SQLITE_OK && stmt, "prepare", db);
    for (int i = 1; i <= count; i++) {
      char kind;
      long long integer;
      double real;
      int n, rc = SQLITE_MISUSE;
      check(scanf(" %c", &kind) == 1, "argument", 0);
      if (kind == 'i' && scanf("%lld", &integer) == 1) rc = sqlite3_bind_int64(stmt, i, integer);
      if (kind == 'f' && scanf("%lf", &real) == 1) rc = sqlite3_bind_double(stmt, i, real);
      if (kind == 'n') rc = sqlite3_bind_null(stmt, i);
      if (kind == 't' && scanf("%d", &n) == 1 && n >= 0 && getchar() == '\n') rc = sqlite3_bind_text(stmt, i, text(n), n, free);
      check(rc == SQLITE_OK, "bind", db);
    }
    int now, high, rc;
    sqlite3_db_status(db, SQLITE_DBSTATUS_TEMPBUF_SPILL, &now, &high, 1);
    long long rows = 0, visited = 0;
    while ((rc = sqlite3_step(stmt)) == SQLITE_ROW) rows++;
    check(rc == SQLITE_DONE, "step", db);
    sqlite3_int64 visits = 0;
    for (int i = 0; sqlite3_stmt_scanstatus_v2(stmt, i, SQLITE_SCANSTAT_NVISIT, 0, &visits) == 0; i++) visited += visits;
    check(sqlite3_db_status(db, SQLITE_DBSTATUS_TEMPBUF_SPILL, &now, &high, 0) == SQLITE_OK, "spill", db);
    printf("%lld %lld %d %d %d\n", rows, visited, sqlite3_stmt_status(stmt, SQLITE_STMTSTATUS_SORT, 0),
           sqlite3_stmt_status(stmt, SQLITE_STMTSTATUS_AUTOINDEX, 0), now);
    sqlite3_finalize(stmt);
    free(sql);
  }
  check(feof(stdin), "end of input", 0);
  return sqlite3_close(db) != SQLITE_OK;
}
