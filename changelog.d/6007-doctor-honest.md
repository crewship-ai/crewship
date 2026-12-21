### Fixed

- `crewship doctor` no longer reports false problems:
  - **Unknown word:** `crewship doctor <unknown word>` is an error instead of a silent run of every check.
  - **Server elsewhere:** run on a Docker Compose host, against a remote server, or next to a deb/rpm service, doctor says the server's own files are checked where the server keeps its data. It no longer warns that the database "has never run".
  - **Next steps:** "crewship start" appears only when the server does not answer.
  - **Socket proxy:** under Docker Compose, a stopped socket proxy is named as such, instead of "Docker Engine installed but not running".

### Added

- `crewship doctor` checks free disk space where Crewship keeps its data, and where Docker keeps images when they are on this machine.
