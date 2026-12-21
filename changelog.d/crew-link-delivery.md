### Fixed

- Agents can deliver a file to a linked crew with the new `crewship deliver <file> --crew <slug>` command, and their instructions say how. A delivery to a crew that has not run yet creates its shared folder instead of failing with "file not found". Delivered files land in `shared/incoming/<sending crew slug>/` instead of a folder named by crew ID; earlier deliveries stay where they are. A refused delivery now says why: the link allows work only or viewing files, the link is one-way, or the crews are not linked.
- `crewship crew connect` starts a link at Work only shared-file access, like Settings, and takes `--file-access none|read|read_write`. Its output shows a one-way link as `->` and the file access.
