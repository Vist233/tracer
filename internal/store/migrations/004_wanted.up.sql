-- An account that a process could not get enough money from, while others may hold some idle (BUG-37).
ALTER TABLE accounts ADD COLUMN wanted_at timestamptz;
