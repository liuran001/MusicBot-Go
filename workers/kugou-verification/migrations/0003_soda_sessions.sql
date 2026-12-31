CREATE TABLE IF NOT EXISTS soda_sessions (
    id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    config TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'done')),
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS soda_sessions_expiry ON soda_sessions(expires_at);
CREATE TABLE IF NOT EXISTS soda_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    request TEXT NOT NULL,
    response TEXT,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS soda_requests_session ON soda_requests(session_id);
