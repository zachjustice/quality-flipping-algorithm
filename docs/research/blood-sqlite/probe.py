"""Report SQL acceptance by Blood's bsqlite CLI. Run from the QFA root."""
from pathlib import Path
import subprocess
import sys
import tempfile

binary = Path(sys.argv[1]).resolve()
store = Path("internal/store/store.go").read_text()
market = store.split("const schema = `", 1)[1].split("`", 1)[0]
quote = store.split("query = `WITH RECURSIVE ", 1)[1].split("`", 1)[0]
journal = Path("internal/journal/testdata/schema_v58.sql").read_text()
index = "CREATE INDEX offers_character_item_last_move"
start = journal.index(index)
end = journal.index(";", start) + 1


def probe(name, sql, directory):
    result = subprocess.run(
        [binary, ":memory:"], input=sql, text=True, capture_output=True,
        cwd=directory, timeout=30, check=False,
    )
    print(name, result.returncode, result.stdout.strip(), result.stderr.strip())


with tempfile.TemporaryDirectory() as tmp:
    for schema in sorted(Path("internal/journal/testdata").glob("schema_v*.sql")):
        probe(schema.stem, schema.read_text(), tmp)
    probe("v58 minus one index", journal[:start] + journal[end:], tmp)
    probe("market", market, tmp)
    probe("market cleanup", market + """
        SELECT COUNT(*) FROM pragma_table_info('suggestions') WHERE name='user_id';
    """, tmp)
    # Substitute constants only in this CLI probe. Binding needs a driver test.
    query = ("WITH RECURSIVE " + quote + "42) ORDER BY f.ts ASC, f.item_id ASC;")
    probe("quote", market + "INSERT INTO five_minute(ts,item_id) VALUES(300,42);"
          + query.replace("?1", "0").replace("?2", "600"), tmp)
    probe("correlation", """
        CREATE TABLE t(a); INSERT INTO t VALUES(1),(2);
        SELECT a FROM t x WHERE NOT EXISTS (SELECT 1 FROM t y WHERE y.a < x.a);
    """, tmp)
    probe("quick", "PRAGMA quick_check;", tmp)
    probe("integrity", "PRAGMA integrity_check;", tmp)
    probe("fk table", "SELECT count(*) FROM pragma_foreign_key_check;", tmp)
    probe("backup", "CREATE TABLE t(a); VACUUM INTO 'copy.db';", tmp)
    probe("attachment", "ATTACH DATABASE ':memory:' AS src; DETACH DATABASE src;", tmp)
    probe("temp", "CREATE TEMP TABLE t(a);", tmp)
    probe("json", "SELECT json_group_object('k',2);", tmp)
