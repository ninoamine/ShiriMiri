CREATE TABLE paas (
    id         BIGSERIAL PRIMARY KEY,
    context    TEXT NOT NULL,
    name       TEXT NOT NULL,
    type       TEXT NOT NULL,
    mode       TEXT NOT NULL,
    config     JSONB NOT NULL DEFAULT '{}',
    secret     BYTEA,
    status     TEXT NOT NULL DEFAULT '',
    message    TEXT NOT NULL DEFAULT '',
    namespace  TEXT NOT NULL DEFAULT '',
    release    TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX paas_context_name ON paas (lower(context), lower(name));
