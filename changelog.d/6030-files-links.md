- ⚠️ **Behaviour change: Files no longer changes files through a symbolic link.**
  Saving, creating a folder, moving or copying through a link answers `409` and
  asks for the original path. Deleting a link removes only the link. A download
  through a link, such as `latest.md`, works when you may read the file it leads
  to; otherwise the answer is `404`. After an upgrade, a file that only the crew
  container can read may answer `409` until that container is replaced. Docker
  and Podman crews do this on their own at the next start that finds the crew
  idle, so you do not need to restart them. Apple Containers crews are not
  replaced automatically.
