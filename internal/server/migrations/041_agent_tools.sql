-- The tools of the restore stick: the state they report (disks, jobs) and
-- a mailbox for requests from management tools to the stick, answered on
-- the agent's next poll.
ALTER TABLE agents ADD COLUMN tools JSONB;
CREATE TABLE agent_messages (
    id           BIGSERIAL PRIMARY KEY,
    agent_id     BIGINT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    body         JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at TIMESTAMPTZ,
    reply        JSONB,
    replied_at   TIMESTAMPTZ
);
CREATE INDEX agent_messages_open ON agent_messages (agent_id) WHERE delivered_at IS NULL;
