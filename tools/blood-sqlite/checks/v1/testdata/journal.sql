-- Runs after accounts.sql. The same offer ids exist under both owners.

-- both owners hold the same offer
-- args ["alice", "alice-main", 100, "bob", "bob-main", 900]
-- want changes 2
INSERT INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, slot, state, posted_at_ms, imported_at_ms, spent)
VALUES (?1, ?2, 'o1', 554, 'Fire rune', 1, ?3, 10, 20, 1, 'BUYING', 1000, 1000, ?3 * 10),
       (?4, ?5, 'o1', 554, 'Fire rune', 1, ?6, 10, 20, 1, 'BUYING', 1000, 1000, ?6 * 10)

-- triggers count one revision for each owner
-- want ["alice-main", 1]
-- want ["bob-main", 1]
SELECT character_id, offer_revision FROM characters WHERE offer_revision > 0 ORDER BY character_id

-- an update moves only its own owner's revision
-- args ["alice", "alice-main", "o1"]
-- want changes 1
UPDATE ge_offers SET qty_filled = 12 WHERE user_id = ? AND character_id = ? AND uuid = ?

-- want ["alice-main", 2]
-- want ["bob-main", 1]
SELECT character_id, offer_revision FROM characters WHERE offer_revision > 0 ORDER BY character_id

-- the same id twice under one owner
-- want code 1555 UNIQUE constraint failed: ge_offers.user_id, ge_offers.character_id, ge_offers.uuid
INSERT INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, state, imported_at_ms)
VALUES ('alice', 'alice-main', 'o1', 1, 'x', 1, 1, 0, 1, 'BUYING', 1)

-- another owner's Character
-- want code 787 FOREIGN KEY constraint failed
INSERT INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, state, imported_at_ms)
VALUES ('alice', 'bob-main', 'o2', 1, 'x', 1, 1, 0, 1, 'BUYING', 1)

-- another owner's offer as evidence
-- want code 787 FOREIGN KEY constraint failed
INSERT INTO ge_offer_observations (user_id, character_id, event_id, offer_uuid, offer_seq, observed_at_ms, qty_filled, state, kind, received_at_ms)
VALUES ('bob', 'bob-alt', 'e1', 'o1', 0, 1, 1, 'BUYING', 'posted', 1)

-- moving an offer to another owner breaks its keys
-- want code 787 FOREIGN KEY constraint failed
UPDATE ge_offers SET user_id = 'bob' WHERE user_id = 'alice' AND uuid = 'o1'

-- a unique column, not a primary key
-- want code 2067 UNIQUE constraint failed: users.email_key
INSERT INTO users (user_id, email, email_key, display_name, status, role, created_at_ms, updated_at_ms)
VALUES ('carol', 'x', 'bob@example.com', 'x', 'pending', 'user', 1, 1)

-- a missing value
-- want code 1299 NOT NULL constraint failed: users.email
INSERT INTO users (user_id, email_key, display_name, status, role, created_at_ms, updated_at_ms)
VALUES ('carol', 'x', 'x', 'pending', 'user', 1, 1)

-- a CHECK of one column
-- want code 275 CHECK constraint failed: role IN ('user', 'admin')
UPDATE users SET role = 'root' WHERE user_id = 'alice'

-- a CHECK across columns
-- want code 275 CHECK constraint failed: (membership = 'unknown') = (membership_observed_at_ms IS NULL)
UPDATE characters SET membership = 'member' WHERE character_id = 'alice-main'

-- a trigger that aborts keeps the row
-- want code 1811 ge_offers needs a known state and qty_filled <= qty_total
UPDATE ge_offers SET qty_filled = 21 WHERE user_id = 'alice' AND uuid = 'o1'

-- want [12, 2]
SELECT o.qty_filled, c.offer_revision FROM ge_offers o JOIN characters c USING (user_id, character_id) WHERE o.user_id = 'alice'

-- one refused row takes the whole statement back
-- want code 1811 an active Account needs email_verified_at_ms
INSERT INTO users (user_id, email, email_key, display_name, status, role, created_at_ms, updated_at_ms)
VALUES ('dave', 'd', 'd', 'd', 'pending', 'user', 1, 1), ('erin', 'e', 'e', 'e', 'active', 'user', 1, 1)

-- want [2]
SELECT count(*) FROM users

-- json_valid refuses text that is not JSON
-- want code 275 CHECK constraint failed: json_valid(config_json)
INSERT INTO recommendations (user_id, character_id, created_at_ms, source, git_sha, semantics, config_json)
VALUES ('alice', 'alice-main', 1, 'cli', 'x', 1, '{')

-- json_valid takes RFC 8259 only
-- want code 275 CHECK constraint failed: json_valid(config_json)
INSERT INTO recommendations (user_id, character_id, created_at_ms, source, git_sha, semantics, config_json)
VALUES ('alice', 'alice-main', 1, 'cli', 'x', 1, '{a:1}')

-- one request key for each Character, and any number without a key
-- args ["{\"b\":[1,2.50,\"é\"]}"]
-- want changes 4
INSERT INTO recommendations (recommendation_id, user_id, character_id, created_at_ms, source, git_sha, semantics, config_json, request_key, request_hash)
VALUES (1, 'alice', 'alice-main', 1, 'cli', 'x', 1, ?1, 'k', 'h'), (2, 'bob', 'bob-main', 1, 'cli', 'x', 1, ?1, 'k', 'h'),
       (3, 'alice', 'alice-main', 1, 'cli', 'x', 1, ?1, NULL, NULL), (4, 'alice', 'alice-main', 1, 'cli', 'x', 1, ?1, NULL, NULL)

-- the partial unique index
-- want code 2067 UNIQUE constraint failed: recommendations.user_id, recommendations.character_id, recommendations.request_key
INSERT INTO recommendations (user_id, character_id, created_at_ms, source, git_sha, semantics, config_json, request_key, request_hash)
VALUES ('alice', 'alice-main', 2, 'cli', 'x', 1, '{}', 'k', 'other')

-- a row that enters the partial index conflicts there
-- want code 2067 UNIQUE constraint failed: recommendations.user_id, recommendations.character_id, recommendations.request_key
UPDATE recommendations SET request_key = 'k', request_hash = 'h' WHERE recommendation_id = 3

-- and one that leaves it frees its key
-- want changes 1
UPDATE recommendations SET request_key = NULL, request_hash = NULL WHERE recommendation_id = 1

-- want changes 1
UPDATE recommendations SET request_key = 'k', request_hash = 'h' WHERE recommendation_id = 3

-- JSON functions, with their storage classes
-- want ["b", "array", "[1,2.50,\"é\"]", 2.5, "real", 3]
SELECT e.key, e.type, e.value, json_extract(r.config_json, '$.b[1]'), typeof(r.config_json ->> '$.b[1]'), json_array_length(r.config_json, '$.b')
FROM recommendations r, json_each(r.config_json) e WHERE r.recommendation_id = 1

-- an insert that conflicts only with a partial index, as freeSlot does
-- want changes 0
INSERT INTO character_slots (slot_id, user_id, kind, created_at_ms)
VALUES ('second-free', 'alice', 'free', 2) ON CONFLICT (user_id) WHERE kind = 'free' DO NOTHING

-- want code 2067 UNIQUE constraint failed: character_slots.user_id
INSERT INTO character_slots (slot_id, user_id, kind, created_at_ms) VALUES ('second-free', 'alice', 'free', 2)

-- a second open assignment
-- want code 2067 UNIQUE constraint failed: character_assignments.user_id, character_assignments.slot_id
INSERT INTO character_assignments (assignment_id, user_id, slot_id, character_id, assigned_at_ms)
VALUES ('alice-2', 'alice', 'alice-free', 'alice-alt', 2)

-- UPDATE RETURNING on one row, on none, and again
-- args [5, "alice", "alice-free"]
-- want ["alice-main"]
UPDATE character_assignments SET ended_at_ms = ? WHERE user_id = ? AND slot_id = ? AND ended_at_ms IS NULL RETURNING character_id

-- args [6, "alice", "alice-free"]
-- want none
UPDATE character_assignments SET ended_at_ms = ? WHERE user_id = ? AND slot_id = ? AND ended_at_ms IS NULL RETURNING character_id

-- an ended assignment leaves the slot open
-- want changes 1
INSERT INTO character_assignments (assignment_id, user_id, slot_id, character_id, assigned_at_ms)
VALUES ('alice-2', 'alice', 'alice-free', 'alice-alt', 7)

-- the previous holder, by a correlated subquery
-- want ["alice-free", "alice-alt", 1]
-- want ["bob-free", "bob-main", 1]
SELECT s.slot_id, (SELECT a.character_id FROM character_assignments a WHERE a.user_id = s.user_id AND a.slot_id = s.slot_id
    ORDER BY a.assigned_at_ms DESC, a.rowid DESC LIMIT 1),
  EXISTS (SELECT 1 FROM character_assignments a WHERE a.user_id = s.user_id AND a.slot_id = s.slot_id AND a.ended_at_ms IS NULL)
FROM character_slots s ORDER BY s.slot_id

-- four more buys for the expression index: closed, reopened order, no times, tie
-- want changes 4
INSERT INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, state, posted_at_ms, completed_at_ms, imported_at_ms)
VALUES ('alice', 'alice-main', 'o2', 554, 'Fire rune', 1, 102, 5, 5, 'BOUGHT', 500, 3000, 1),
       ('alice', 'alice-main', 'o3', 554, 'Fire rune', 1, 103, 5, 5, 'BOUGHT', 2000, NULL, 1),
       ('alice', 'alice-main', 'o4', 554, 'Fire rune', 1, 104, 5, 5, 'BOUGHT', NULL, NULL, 1),
       ('alice', 'alice-main', 'o5', 554, 'Fire rune', 1, 105, 5, 5, 'BOUGHT', 9000, 2000, 1)

-- the last price reads the expression index in order
-- args ["alice", "alice-main", 554, 1]
-- want [5, 0, 58, "SEARCH ge_offers USING INDEX offers_character_item_last_move (user_id=? AND character_id=? AND item_id=? AND is_buy=?)"]
EXPLAIN QUERY PLAN SELECT price FROM ge_offers
WHERE user_id = ? AND character_id = ? AND item_id = ? AND is_buy = ? AND pairing = 'none'
ORDER BY COALESCE(completed_at_ms, posted_at_ms, 0) DESC, uuid DESC LIMIT 1

-- want ["o2", 3000]
-- want ["o5", 2000]
-- want ["o3", 2000]
-- want ["o1", 1000]
-- want ["o4", 0]
SELECT uuid, COALESCE(completed_at_ms, posted_at_ms, 0) FROM ge_offers INDEXED BY offers_character_item_last_move
WHERE user_id = 'alice' AND character_id = 'alice-main' AND item_id = 554 AND is_buy = 1 AND pairing = 'none'
ORDER BY COALESCE(completed_at_ms, posted_at_ms, 0) DESC, uuid DESC

-- NULL to a time and back moves the entry
-- want changes 1
UPDATE ge_offers SET completed_at_ms = 4000 WHERE uuid = 'o4'

-- want changes 1
UPDATE ge_offers SET completed_at_ms = NULL WHERE uuid = 'o2'

-- pairing takes an entry out of the index
-- want changes 1
UPDATE ge_offers SET pairing = 'paired', duplicate_of = 'o1' WHERE uuid = 'o5'

-- want ["o4", 4000]
-- want ["o3", 2000]
-- want ["o1", 1000]
-- want ["o2", 500]
SELECT uuid, COALESCE(completed_at_ms, posted_at_ms, 0) FROM ge_offers INDEXED BY offers_character_item_last_move
WHERE user_id = 'alice' AND character_id = 'alice-main' AND item_id = 554 AND is_buy = 1 AND pairing = 'none'
ORDER BY COALESCE(completed_at_ms, posted_at_ms, 0) DESC, uuid DESC

-- a pair stays a pair
-- want code 1811 ge_offers.pairing is set once
UPDATE ge_offers SET pairing = 'none', duplicate_of = NULL WHERE uuid = 'o5'

-- REPLACE runs no DELETE trigger, so an INSERT trigger guards the target
-- want code 1811 ge_offers.pairing target stays counted and cannot be replaced
INSERT OR REPLACE INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, state, imported_at_ms)
VALUES ('alice', 'alice-main', 'o1', 1, 'x', 1, 1, 0, 1, 'BUYING', 1)

-- a rolled back transaction leaves the index and the revision as they were, at
-- 2 and then 4 inserts and 3 updates
-- want ok
BEGIN IMMEDIATE

-- want changes 5
UPDATE ge_offers SET completed_at_ms = 8000 WHERE user_id = 'alice'

-- want ok
ROLLBACK

-- want ["o4", 9]
SELECT o.uuid, c.offer_revision FROM ge_offers o JOIN characters c USING (user_id, character_id)
WHERE o.user_id = 'alice' AND o.pairing = 'none' AND o.item_id = 554 AND o.is_buy = 1
ORDER BY COALESCE(o.completed_at_ms, o.posted_at_ms, 0) DESC LIMIT 1

-- UPSERT keeps the row, adds up both sides and reports one change
-- args ["alice", "alice-main", "o1", "not_flip", 10]
-- want changes 1
INSERT INTO flip_overrides (user_id, character_id, uuid, override, updated_at_ms) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, character_id, uuid) DO UPDATE SET override = excluded.override, updated_at_ms = excluded.updated_at_ms

-- args ["alice", "alice-main", "o1", "force_flip", 11]
-- want changes 1
INSERT INTO flip_overrides (user_id, character_id, uuid, override, updated_at_ms) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (user_id, character_id, uuid) DO UPDATE SET override = excluded.override, updated_at_ms = updated_at_ms + excluded.updated_at_ms

-- want ["alice", "force_flip", 21]
SELECT user_id, override, updated_at_ms FROM flip_overrides

-- an UPSERT that its WHERE refuses
-- want changes 0
INSERT INTO flip_overrides (user_id, character_id, uuid, override, updated_at_ms) VALUES ('alice', 'alice-main', 'o1', 'not_flip', 5)
ON CONFLICT (user_id, character_id, uuid) DO UPDATE SET override = excluded.override WHERE excluded.updated_at_ms > updated_at_ms

-- INSERT OR IGNORE skips the key but not a missing parent
-- want changes 1
INSERT OR IGNORE INTO notified_fills (user_id, character_id, uuid, notified_at_ms) VALUES ('alice', 'alice-main', 'o1', 1), ('alice', 'alice-main', 'o1', 2)

-- want code 787 FOREIGN KEY constraint failed
INSERT OR IGNORE INTO notified_fills (user_id, character_id, uuid, notified_at_ms) VALUES ('bob', 'bob-main', 'o2', 1)

-- RETURNING with several rows, each storage class and an expression
-- args [0.1, {"blob": "00ff"}, "a\u0000b", null, -9223372036854775808]
-- want ["r1", 0.1, x'00ff', "a\x00b", null, -9223372036854775808, "blob"]
-- want ["r2", 0.1, x'00ff', "a\x00b", null, -9223372036854775808, "blob"]
INSERT INTO security_events (event_id, occurred_at_ms, event_type, outcome, metadata_json) VALUES ('r1', 1, 'x', 'x', '{}'), ('r2', 2, 'x', 'x', '{}')
RETURNING event_id, ?1, ?2, ?3, ?4, ?5, typeof(?2)

-- column affinity turns text and reals into integers only when nothing is lost
-- args ["12", 13.0, 1.5]
-- want [12, "integer", 13, "integer", 1.5, "real"]
UPDATE security_events SET occurred_at_ms = 0 WHERE event_id = 'r1'
RETURNING (SELECT CAST(?1 AS INTEGER)), 'integer', CAST(?2 AS INTEGER), 'integer', ?3, typeof(?3)

-- args ["12", 1.5]
-- want changes 2
INSERT INTO security_events (event_id, occurred_at_ms, event_type, outcome, metadata_json) VALUES ('a1', ?1, 'x', 'x', '{}'), ('a2', ?2, 'x', 'x', '{}')

-- want ["a1", 12, "integer"]
-- want ["a2", 1.5, "real"]
SELECT event_id, occurred_at_ms, typeof(occurred_at_ms) FROM security_events WHERE event_id LIKE 'a%' ORDER BY event_id

-- cascades reach grandchildren in WITHOUT ROWID tables and count only the parent
-- want changes 2
INSERT INTO suggestions (user_id, character_id, recommendation_id, item_id, name, buy_price, sell_price, qty, net_unit, e_profit, p_buy, p_sell, q, horizon_hours)
VALUES ('alice', 'alice-main', 1, 554, 'Fire rune', 1, 2, 3, 0.1, 1e300, 0.5, 1, 0.3, 4), ('bob', 'bob-main', 2, 554, 'Fire rune', 1, 2, 3, -0.0, 5e-324, 0.5, 1, 0.3, 4)

-- want ["alice", 0.1, 1e+300, 1.0]
-- want ["bob", 0.0, 5e-324, 1.0]
SELECT user_id, net_unit, e_profit, p_sell FROM suggestions ORDER BY user_id

-- want changes 1
INSERT INTO decisions (user_id, character_id, decided_at_ms, recommendation_id, item_id, action, buy, sell, qty, net_unit, offer_uuid, decision_id)
VALUES ('alice', 'alice-main', 1, 1, 554, 'accept', 1, 2, 3, 0.1, 'o1', 'd1')

-- want changes 1
DELETE FROM recommendations WHERE recommendation_id = 1

-- want ["bob", 0]
SELECT user_id, (SELECT count(*) FROM decisions) FROM suggestions

-- an AUTOINCREMENT id is not used again
-- want changes 1
DELETE FROM recommendations WHERE recommendation_id = 4

-- want [5]
INSERT INTO recommendations (user_id, character_id, created_at_ms, source, git_sha, semantics, config_json) VALUES ('alice', 'alice-main', 1, 'cli', 'x', 1, '{}') RETURNING recommendation_id

-- a parent with children that do not cascade
-- want code 787 FOREIGN KEY constraint failed
DELETE FROM characters WHERE character_id = 'alice-main'

-- a deferred violation fails the COMMIT and keeps the transaction open
-- want ok
BEGIN IMMEDIATE

-- want ok
PRAGMA defer_foreign_keys = ON

-- want changes 1
DELETE FROM characters WHERE character_id = 'alice-main'

-- want code 787 FOREIGN KEY constraint failed
COMMIT

-- want ok
ROLLBACK

-- want ["alice-main"]
SELECT character_id FROM characters WHERE character_id = 'alice-main'

-- a savepoint undoes its own part
-- want ok
BEGIN IMMEDIATE

-- want changes 1
UPDATE users SET display_name = 'kept' WHERE user_id = 'alice'

-- want ok
SAVEPOINT s

-- want changes 1
UPDATE users SET display_name = 'undone' WHERE user_id = 'alice'

-- want ok
ROLLBACK TO s

-- want ok
RELEASE s

-- want ok
COMMIT

-- want ["kept"]
SELECT display_name FROM users WHERE user_id = 'alice'

-- the latest name of each item, as the research export ranks it
-- want [554, "Fire rune", 1]
SELECT item_id, item_name, n FROM (SELECT item_id, item_name, ROW_NUMBER() OVER (PARTITION BY item_id ORDER BY imported_at_ms DESC, uuid) AS n FROM ge_offers) WHERE n = 1

-- a prepared statement needs a table that exists
-- want code 1 no such table: runs
SELECT * FROM runs

-- want code 1 near "users": syntax error
SELECT 1 FORM users

-- deleting an owner's rows leaves the other's
-- want changes 1
DELETE FROM ge_offers WHERE user_id = 'alice' AND uuid = 'o5'

-- want changes 4
DELETE FROM ge_offers WHERE user_id = 'alice'

-- want ["bob", "o1", 900]
SELECT user_id, uuid, price FROM ge_offers

-- want [0, 0]
SELECT (SELECT count(*) FROM flip_overrides), (SELECT count(*) FROM notified_fills)
