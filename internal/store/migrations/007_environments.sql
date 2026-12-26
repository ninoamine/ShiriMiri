-- An environment is a named entry inside a context (staging, production...).
-- Names are unique within a context, ignoring case.
CREATE TABLE environments (
    id          BIGSERIAL PRIMARY KEY,
    context     TEXT NOT NULL,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX environments_context_name ON environments (lower(context), lower(name));
