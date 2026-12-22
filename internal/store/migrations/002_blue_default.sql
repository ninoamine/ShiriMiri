ALTER TABLE contexts ALTER COLUMN color SET DEFAULT '#3b82f6';
UPDATE contexts SET color = '#3b82f6' WHERE color = '#e9c46a';
