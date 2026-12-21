-- Claim codes of the stick creator: the encrypted medium of one restore
-- stick, picked up once by the Windows program with the code the user typed.
-- The server only knows a hash of the code and cannot decrypt the blob.
CREATE TABLE stick_claims (
    id         TEXT PRIMARY KEY,
    blob       BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);
