-- The all-boards feed lists posts newest first across every board.
CREATE INDEX posts_by_time ON posts(created_at, id);
