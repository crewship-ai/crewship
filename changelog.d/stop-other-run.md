- **Stopping an agent works beside what another agent left running.** A detached
  background process of another run kept the stop from being confirmed, and the
  stopped agent stayed unavailable until its crew was stopped. It is now told
  apart by the run it belongs to. A process that says nothing about its run still
  keeps the agent unavailable.
