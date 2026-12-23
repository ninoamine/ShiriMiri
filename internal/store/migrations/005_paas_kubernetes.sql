-- Databases that ran the S3/Garage branch's version of 004 have extra columns
-- (mode is NOT NULL) and S3 rows. Make them match the Kubernetes-only schema.
-- A no-op on a database created by this branch's 004.
DELETE FROM paas WHERE type <> 'kubernetes';
ALTER TABLE paas DROP COLUMN IF EXISTS mode, DROP COLUMN IF EXISTS namespace, DROP COLUMN IF EXISTS release;
