-- Two Accounts with two Characters each. The main ones hold the free slot.
-- want changes 2
INSERT INTO users (user_id, email, email_key, display_name, status, role, email_verified_at_ms, created_at_ms, updated_at_ms)
VALUES ('alice', 'Alice@example.com', 'alice@example.com', 'Alice', 'active', 'user', 1, 1, 1),
       ('bob', 'bob@example.com', 'bob@example.com', 'Bob', 'active', 'admin', 1, 1, 1)

-- want changes 4
INSERT INTO characters (character_id, user_id, account_hash, membership, linked_at_ms)
VALUES ('alice-main', 'alice', 9223372036854775807, 'unknown', 1), ('alice-alt', 'alice', -9223372036854775808, 'unknown', 1),
       ('bob-main', 'bob', 9223372036854775807, 'unknown', 1), ('bob-alt', 'bob', 0, 'unknown', 1)

-- want changes 2
INSERT INTO primary_characters (user_id, character_id) VALUES ('alice', 'alice-main'), ('bob', 'bob-main')

-- want changes 2
INSERT INTO character_slots (slot_id, user_id, kind, created_at_ms) VALUES ('alice-free', 'alice', 'free', 1), ('bob-free', 'bob', 'free', 1)

-- want changes 2
INSERT INTO character_assignments (assignment_id, user_id, slot_id, character_id, assigned_at_ms)
VALUES ('alice-1', 'alice', 'alice-free', 'alice-main', 1), ('bob-1', 'bob', 'bob-free', 'bob-main', 1)
