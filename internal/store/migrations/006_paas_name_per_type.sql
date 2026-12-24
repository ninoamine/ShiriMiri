-- A name only has to be unique among the PaaS of one type in a context, so a
-- Kubernetes cluster and an S3 service can share a name. Existing rows are kept.
DROP INDEX IF EXISTS paas_context_name;
CREATE UNIQUE INDEX paas_context_type_name ON paas (lower(context), type, lower(name));
