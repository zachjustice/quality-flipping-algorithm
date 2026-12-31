-- One Account with a row in every table that an Account can own. The test
-- replaces {id}, {name} and the digit {n}. Text and blobs that must not leave
-- the host contain {name}, numbers that must not contain 777000777, 88880000,
-- 50000 or 60000. Everything else may be exported.

-- want changes 1
INSERT INTO users (user_id, email, email_key, display_name, status, role, email_verified_at_ms, created_at_ms, updated_at_ms)
VALUES ('{id}', '{name}@example.com', '{name}@example.com', '{name} display', 'active', 'admin', 777000777{n}, {n}001, 777000778{n})

-- want changes 1
INSERT INTO password_credentials VALUES ('{id}', '{name}-password', 777000777{n})

-- want changes 1
INSERT INTO plugin_devices (device_id, user_id, name, created_at_ms, last_seen_at_ms) VALUES ('{name}-device', '{id}', '{name} laptop', 777000777{n}, 777000777{n})

-- want changes 2
INSERT INTO characters (character_id, user_id, account_hash, display_name, membership, membership_observed_at_ms, linked_at_ms)
VALUES ('{name}-main', '{id}', 88880000{n}1, '{name} main', 'member', {n}003, {n}004), ('{name}-alt', '{id}', 88880000{n}2, '{name} alt', 'unknown', NULL, {n}005)

-- want changes 1
INSERT INTO primary_characters VALUES ('{id}', '{name}-main')

-- want changes 2
INSERT INTO character_slots (slot_id, user_id, kind, created_at_ms) VALUES ('{name}-free', '{id}', 'free', 1), ('{name}-bought', '{id}', 'purchased', 1)

-- want changes 2
INSERT INTO character_assignments (assignment_id, user_id, slot_id, character_id, assigned_at_ms)
VALUES ('{name}-1', '{id}', '{name}-free', '{name}-main', 1), ('{name}-2', '{id}', '{name}-bought', '{name}-alt', 1)

-- want changes 1
INSERT INTO character_connections (handle_digest, user_id, account_hash, display_name, membership, created_at_ms, expires_at_ms)
VALUES ('{name}-handle', '{id}', 88880000{n}3, '{name} new', 'unknown', 1, 2)

-- The newest name of an item is the one of the highest id. Ids run against time.
-- want changes 3
INSERT INTO recommendations (recommendation_id, user_id, character_id, created_at_ms, score_generated_at_ms, source, git_sha, semantics, config_json, request_key, request_hash, response_json, served_assignment_id)
VALUES (50000{n}1, '{id}', '{name}-main', {n}030, NULL, 'cli', 'sha{n}', 1, '{}', NULL, NULL, NULL, NULL),
       (50000{n}2, '{id}', '{name}-main', {n}020, {n}019, 'recommendation', 'sha{n}', 2,
        '{"n_slots":{n},"holdings":{"560":{n}5,"nested":[1,{"deep":null}]},"blacklist_ids":[{n},2.5],"members":true,"user_agent":"flip {name}@example.com","journal_path":"/home/{name}/journal.db","db_path":"/home/{name}/m.db","cache_dir":"/home/{name}","{name}":1}',
        '{name}-key', '{name}-hash', '{"for":"{name}"}', '{name}-1'),
       (50000{n}3, '{id}', '{name}-alt', {n}010, NULL, 'import', 'sha{n}', 2, '{"access_decision":"free"}', '{name}-key', '{name}-hash', NULL, NULL)

-- want changes 3
INSERT INTO suggestions (user_id, character_id, recommendation_id, item_id, name, buy_price, sell_price, qty, net_unit, e_profit, p_buy, p_sell, p_buy_lcb, q, horizon_hours)
VALUES ('{id}', '{name}-main', 50000{n}1, 560, 'Early rune {n}', 10{n}, 120, 10, 5.5, 50.25, 0.5, 1, NULL, 0.3, 8),
       ('{id}', '{name}-main', 50000{n}2, 560, 'Middle rune {n}', 11{n}, 120, 10, -5, 1e-9, 0, 1, 0.1, 0.3, 4),
       ('{id}', '{name}-alt', 50000{n}3, 560, 'Late rune {n}', 12{n}, 120, 10, 5, 50, 0.5, 0.5, 0.25, 0.3, 4)

-- The copy sorts before its original, so its foreign key holds only at COMMIT.
-- want changes 4
INSERT INTO ge_offers (user_id, character_id, uuid, device_id, item_id, item_name, is_buy, price, qty_filled, qty_total, slot, state, completed_at_ms, posted_at_ms, imported_at_ms, spent, origin, departed, pairing, duplicate_of, first_state, first_qty_filled)
VALUES ('{id}', '{name}-main', '{name}-offer', '{name}-device', 560, 'rune of {name}', 1, 20{n}, 10, 10, 1, 'BOUGHT', {n}041, {n}040, {n}042, 20{n}0, 'posted', 0, 'none', NULL, NULL, NULL),
       ('{id}', '{name}-main', '{name}-adopted', '{name}-device', 561, 'rune of {name}', 0, 21{n}, 1, 5, 2, 'SELLING', NULL, NULL, {n}043, NULL, 'adopted', 1, 'none', NULL, 'seen by {name}', 1),
       ('{id}', '{name}-main', '{name}-copy', NULL, 560, 'rune of {name}', 1, 20{n}, 10, 10, NULL, 'BOUGHT', NULL, NULL, {n}044, NULL, 'imported', 0, 'paired', '{name}-offer', NULL, NULL),
       ('{id}', '{name}-alt', '{name}-offer', NULL, 561, 'rune of {name}', 1, 22{n}, 0, 3, NULL, 'BUYING', NULL, NULL, {n}045, NULL, 'adopted', 0, 'none', NULL, 'BUYING', 0)

-- want changes 2
INSERT INTO ge_offer_observations (user_id, character_id, event_id, device_id, offer_uuid, offer_seq, observed_at_ms, qty_filled, spent, state, kind, unresolved_reason, submitted_parent, received_at_ms)
VALUES ('{id}', '{name}-main', '{name}-event-1', '{name}-device', '{name}-offer', 0, {n}040, 10, 20{n}0, 'BOUGHT', 'terminal', NULL, NULL, {n}041),
       ('{id}', '{name}-main', '{name}-event-2', NULL, '{name}-offer', 1, {n}046, 10, NULL, 'told by {name}', 'snapshot', 'identity_mismatch', '{"by":"{name}"}', {n}047)

-- want changes 2
INSERT INTO decisions (row_id, user_id, character_id, device_id, decided_at_ms, recommendation_id, item_id, action, buy, sell, qty, net_unit, offer_uuid, decision_id)
VALUES (60000{n}1, '{id}', '{name}-main', '{name}-device', {n}035, 50000{n}2, 560, 'accept', 11{n}, 120, 10, -5, '{name}-offer', '{name}-decision-1'),
       (60000{n}2, '{id}', '{name}-main', NULL, {n}036, 50000{n}1, 560, 'skip', 10{n}, 120, 10, 5.5, NULL, '{name}-decision-2')

-- want changes 1
INSERT INTO flip_overrides VALUES ('{id}', '{name}-main', '{name}-adopted', 'not_flip', {n}050)

-- want changes 1
INSERT INTO notified_fills VALUES ('{id}', '{name}-main', '{name}-offer', 1)

-- want changes 1
INSERT INTO usage_windows VALUES ('{id}', 10, 604800010)

-- want changes 1
INSERT INTO usage_ideas VALUES ('{id}', 10, '{name}-main', 560, 10, 11)

-- want changes 1
INSERT INTO usage_uses VALUES ('{id}', 10, '{name}-main', 560, 20)

-- want changes 1
INSERT INTO usage_allocated_buys VALUES ('{id}', '{name}-main', '{name}-offer', 10, 560, 20)

-- want changes 1
INSERT INTO browser_sessions (session_id, user_id, token_hash, data, created_at_ms, last_seen_at_ms, expires_at_ms, authenticated_at_ms, user_agent_label)
VALUES ('{name}-browser', '{id}', '{name}-browser-hash', CAST('cookie of {name}' AS BLOB), 1, 1, 777000777{n}000, 1, 'Browser of {name}')

-- want changes 2
INSERT INTO account_actions (action_id, user_id, token_hash, purpose, target_email, target_email_key, created_at_ms, expires_at_ms)
VALUES ('{name}-reset', '{id}', '{name}-reset-hash', 'reset_password', NULL, NULL, 1, 777000777{n}000),
       ('{name}-change', '{id}', '{name}-change-hash', 'change_email', '{name}2@example.com', '{name}2@example.com', 1, 777000777{n}000)

-- want changes 1
INSERT INTO plugin_sessions (session_id, user_id, device_id, scope, created_at_ms, expires_at_ms) VALUES ('{name}-plugin', '{id}', '{name}-device', 'all', 1, 777000777{n}000)

-- want changes 1
INSERT INTO plugin_access_tokens VALUES ('{name}-access', '{id}', '{name}-plugin', 1, 777000777{n}000)

-- want changes 2
INSERT INTO plugin_refresh_tokens VALUES ('{name}-refresh-1', '{id}', '{name}-plugin', 1, 2, '{name}-refresh-request'), ('{name}-refresh-2', '{id}', '{name}-plugin', 2, NULL, NULL)

-- want changes 1
INSERT INTO plugin_refresh_recoveries VALUES ('{name}-refresh-1', '{id}', '{name}-plugin', '{name}-refresh-2', 777000777{n}000, 2, 777000777{n}000, 1, '{name}-check', CAST('sealed for {name}' AS BLOB))

-- want changes 1
INSERT INTO plugin_authorizations (request_id, client_id, redirect_uri, code_challenge, scope, state, device_name, user_id, device_id, status, created_at_ms, request_expires_at_ms, decided_at_ms, code_hash, code_expires_at_ms)
VALUES ('{name}-auth', 'flip-runelite', 'http://127.0.0.1/{name}', '{name}-challenge', 'all', '{name}-state', '{name} laptop', '{id}', '{name}-device', 'approved', 1, 777000777{n}000, 2, '{name}-code', 777000777{n}000)

-- want changes 1
INSERT INTO billing_accounts (user_id, customer_id, subscription_id, subscription_status, interval, capacity, period_end_ms, stripe_invoice_id) VALUES ('{id}', 'cus_{n}', 'sub_{n}', 'active', 'monthly', 1, 777000777{n}000, 'in_{n}')

-- want changes 1
INSERT INTO billing_purchases (purchase_id, user_id, mutation_key, characters, interval, target_character_id, session_id, checkout_url, status, created_at_ms, checkout_expires_at_ms)
VALUES ('{name}-purchase', '{id}', '{name}-buy', 1, 'monthly', '{name}-alt', 'cs_{n}', 'https://checkout.example/{name}', 'pending', 1, 1800000123{n}00)

-- want changes 1
INSERT INTO billing_events VALUES ('evt_{n}', 'cus_{n}', 1)

-- want changes 1
INSERT INTO billing_contexts VALUES (CAST('context of {name}' AS BLOB), 1, 'monthly', '{name}-main', 777000777{n}000)

-- want changes 1
INSERT INTO billing_increases (increase_id, user_id, mutation_key, characters, target_character_id, subscription_id, status, created_at_ms) VALUES ('{name}-increase', '{id}', '{name}-more', 3, '{name}-alt', 'sub_{n}', 'pending', 1)

-- want changes 1
INSERT INTO billing_futures VALUES ('{id}', 'sub_{n}', 1, 'annual', 1, 1, '["{name}-main"]', 0)

-- want changes 1
INSERT INTO billing_reduction_mutations VALUES ('{id}', '{name}-less', 1, 1, '["{name}-main"]', 2, '{"kept":"{name}-main"}')

-- want changes 1
INSERT INTO billing_future_mutations VALUES ('{id}', '{name}-stop', 1, 0, 2)

-- want changes 1
INSERT INTO billing_interval_mutations VALUES ('{id}', '{name}-yearly', 1, 'annual', 2)

-- want changes 1
INSERT INTO billing_grace_assignments VALUES ('{id}', '{name}-bought', '{name}-alt', NULL)

-- want changes 1
INSERT INTO security_events VALUES ('event-{n}', {n}, '{id}', '{id}', 'password.changed', 'success', '{name}-request', '{"session_id":"{name}-browser"}')
