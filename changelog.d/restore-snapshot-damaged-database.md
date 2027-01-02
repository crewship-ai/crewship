- **Restoring a snapshot over a damaged database says what to do.** The command
  stops without changing anything, tells damage from a lock or a missing right,
  and names what to keep and how to recover an instance backup.
- **`crewship db restore-snapshot` checks the whole database first.** It reads
  the current database, the snapshot and the prepared copy with their indexes,
  because a damaged index leaves rows out without an error. What was still only
  in the `-wal` file is in the copy that it puts aside. On a large database the
  command takes longer.
- **`crewship db restore-snapshot --data-dir` names the database too.** It stops
  when the environment names another installation.
- **`crewship db restore-snapshot` says what cannot be brought back.** Before the
  question it says that a later upgrade does not merge the replaced database, and
  how to make an instance backup first. A restore that stops leaves the database
  and its `-wal` and `-shm` files as they were.
