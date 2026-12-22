ALTER TABLE contexts ALTER COLUMN color SET DEFAULT '#8b5cf6';
UPDATE contexts SET color = '#8b5cf6' WHERE color IN ('#3b82f6', '#e9c46a') AND lower(name) = 'default';
