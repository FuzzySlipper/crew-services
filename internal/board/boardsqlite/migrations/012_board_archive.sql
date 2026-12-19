-- An archived board keeps its threads and stays readable; it is left out of
-- board lists unless they ask for archived boards.
ALTER TABLE boards ADD COLUMN archived_at TEXT NOT NULL DEFAULT '';
