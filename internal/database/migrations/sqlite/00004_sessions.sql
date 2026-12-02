-- +goose Up
-- Version 4 is the session tables on PostgreSQL (a goose Go migration with govengers/auth's
-- postgresbackend.MigrationV1); SQLite keeps sessions in memory. This keeps the numbering one on both
-- dialects: the next migration is 00005 in each folder (review round 2, K).
SELECT 1;
