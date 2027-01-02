# Migrations

One file per migration. The registry is this directory — there is no central
list to edit, which is the point: two people adding a migration add two files
and cannot conflict.

Filename: `<YYYYMMDDHHMMSS>_<snake_case_name>.sql`

    20260728143000_add_widget_flag.sql

Generate the stamp with `date -u +%Y%m%d%H%M%S`. Versions must be strictly
ascending, which for timestamps means chronological, so append — never insert
a stamp older than one already committed. If your branch sat open while main
gained a newer migration, re-stamp yours before merging.
`scripts/lint-migrations` rejects a new version below the newest one on the
base branch; the only way past it is an entry with a reason in
`scripts/lint-migrations/allow-backdated.txt`.

Why it matters: a back-dated migration is applied out of order on every
database already past it. Crewship reads the ledger as a set (pending = every
registered version missing from `_migrations`; an applied version the binary
does not declare makes it refuse to start), so this is handled, but older
releases compared only the highest version and miss it.

A migration that rewrites existing rows (`UPDATE`, `DELETE`, `INSERT … SELECT`)
only reaches the rows present when it runs. A workspace restore of an older
bundle inserts rows after it already ran, so such a migration needs a scoped
restore replay in `../migrate_restore_replay.go`, or an entry in
`restoreReplayExemptions` (`../migrate_restore_replay_test.go`) saying why it
needs none. `TestFileMigrationsWithDMLDeclareRestoreReplay` enforces this.

`post_deploy/` holds migrations that run AFTER the server starts serving, in
batches, instead of blocking the boot. Read `post_deploy/README.md` before
putting anything there — it is not a free performance win, it is a contract
about what the running code must tolerate.

Migrations needing Go (schema discovery at apply time, SQLite table rebuilds)
still live in the `legacyMigrations` slice in `../migrate.go` (`migrations` is now
the merged registry: that slice plus every file here). Everything expressible
as plain SQL belongs here.

Nothing at or below **v169** may move here or change: those numbers are applied
in databases nobody controls. See `../migrate_version_scheme.go`.
