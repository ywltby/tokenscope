-- Synthetic model attempts. Auxiliary and message tables contain no token facts.
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT);
CREATE TABLE model_usage (
    id TEXT PRIMARY KEY, session_id TEXT, model_id TEXT, started_at INTEGER,
    status TEXT, input_tokens INTEGER, output_tokens INTEGER,
    cache_read_input_tokens INTEGER, cache_creation_input_tokens INTEGER,
    reasoning_tokens INTEGER, logical_request_id TEXT
);
CREATE TABLE message (id TEXT, data TEXT);
INSERT INTO session VALUES ('s', 'C:/fixture/project', 'unused');
INSERT INTO model_usage VALUES
    ('A', 's', 'example', 1700000000123, 'completed', 1000, 100, 300, 200, 40, 'logical'),
    ('B', 's', 'example', 1700000000123, 'running', 1000, 100, 300, 200, 40, 'logical'),
    ('C', 's', 'other-model', 1700000000124, 'error', 40, 3, 0, 0, 1, 'logical'),
    ('D', 's', 'example', 1700000000125, 'error', 0, 0, 0, 0, 0, 'logical'),
    ('E', 's', 'example', 1700000000126, 'cancelled', 0, 0, 0, 0, 0, 'logical');
