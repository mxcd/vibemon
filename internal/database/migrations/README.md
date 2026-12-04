# Migrations

One folder per dialect, the same numbers in both: a migration that one dialect does not need is a
no-op file in the other's folder. Version 4 is the session tables on PostgreSQL, run as a goose Go
migration in `database.go` (govengers/auth's `postgresbackend.MigrationV1`), and `00004_sessions.sql`
on SQLite does nothing. The next migration is 00006 in both folders.
