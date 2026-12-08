-- 0027 · Which Suki an account gets: 'global' (the matchmaker: Play, App Store, web) or
-- 'china' (finding company: the WeChat mini program). Both live on one server. NULL is an
-- account made before this, and means the server's own edition (internal/edition).
ALTER TABLE users ADD COLUMN edition text CHECK (edition IN ('global','china'));
