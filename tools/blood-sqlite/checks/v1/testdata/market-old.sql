-- A market.db from before the Go port, with the two tables that store.Open drops.
-- want ok
CREATE TABLE five_minute (
    ts INTEGER NOT NULL, item_id INTEGER NOT NULL, avg_high_price INTEGER, avg_low_price INTEGER,
    high_price_volume INTEGER NOT NULL DEFAULT 0, low_price_volume INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (ts, item_id)
) WITHOUT ROWID

-- want ok
CREATE TABLE collected_windows (ts INTEGER PRIMARY KEY, fetched_at INTEGER NOT NULL, row_count INTEGER NOT NULL)

-- want ok
CREATE TABLE suggestions (run_ts INTEGER NOT NULL, item_id INTEGER NOT NULL, name TEXT NOT NULL)

-- want changes 2
INSERT INTO collected_windows VALUES (3600, 3700, 2), (3900, 4000, 0)

-- defaults, a missing price and a price given as text
-- want changes 3
INSERT INTO five_minute (ts, item_id, avg_high_price) VALUES (3600, 2, 100), (3600, 1, NULL), (7200, 1, '55')

-- in key order, whatever the order of the inserts
-- want [3600, 1, null, 0]
-- want [3600, 2, 100, 0]
-- want [7200, 1, 55, 0]
SELECT ts, item_id, avg_high_price, low_price_volume FROM five_minute

-- want code 1555 UNIQUE constraint failed: five_minute.ts, five_minute.item_id
INSERT INTO five_minute (ts, item_id) VALUES (3600, 2)

-- REPLACE counts the row it wrote, not the one it removed
-- want changes 1
INSERT OR REPLACE INTO five_minute (ts, item_id, avg_low_price) VALUES (3600, 2, 90)

-- want [100, 90]
SELECT 100, avg_low_price FROM five_minute WHERE ts = 3600 AND item_id = 2 AND avg_high_price IS NULL
