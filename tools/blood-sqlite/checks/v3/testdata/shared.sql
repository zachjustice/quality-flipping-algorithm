-- What no single Account owns, after account.sql for alice (1) and bob (2).

-- want changes 1
INSERT INTO bootstrap_state VALUES (1, 1, '{alice}')

-- want changes 1
INSERT INTO security_events VALUES ('event-3', 3, '{bob}', '{alice}', 'operator.note', 'success', 'request-3', '{"reason":"alice asked"}')

-- want changes 1
INSERT INTO security_events VALUES ('event-4', 4, '{alice}', '{bob}', 'operator.note', 'success', 'request-4', '{"reason":"alice did it"}')

-- want changes 1
INSERT INTO browser_sessions (session_id, token_hash, data, created_at_ms, last_seen_at_ms, expires_at_ms, user_agent_label) VALUES ('anonymous', 'anonymous-hash', x'00', 1, 1, 7770007770000, 'Firefox')

-- want changes 1
INSERT INTO plugin_authorizations (request_id, client_id, redirect_uri, code_challenge, scope, state, device_name, status, created_at_ms, request_expires_at_ms)
VALUES ('undecided', 'flip-runelite', 'http://127.0.0.1/cb', 'challenge', 'all', 'state', 'desktop', 'pending', 1, 7770007770000)

-- want changes 1
INSERT INTO billing_cancellations VALUES ('cus_old', NULL, 1, 1, 0, 7770007770000)
