- **An agent is no longer stopped for writing a lot.** A run from a package installation ended
  after 64 MB of output. It now goes on, and Crewship keeps the newest part. Where older output
  is missing, the history of the run says so. Before you return to an older version, let agents
  that wrote this much finish: the older version cannot close or clean up such a run.
