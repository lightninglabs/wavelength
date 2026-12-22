-- Who opens and closes this wallet's Ark channels. A missing row means the
-- wallet never chose, which leaves every channel to explicit requests.
CREATE TABLE IF NOT EXISTS ark_channel_mode (
    id INTEGER PRIMARY KEY NOT NULL CHECK (id = 1),
    -- 0 is manual, 1 is automatic and 2 is closing.
    mode INTEGER NOT NULL CHECK (mode BETWEEN 0 AND 2)
);
