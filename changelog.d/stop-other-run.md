- **Stopping an agent works beside what another agent left running.** A detached
  background process of another run kept the stop from being confirmed, and the
  stopped agent stayed unavailable until its crew was stopped. It is now told
  apart by the run it belongs to. A process that says nothing about its run still
  keeps the agent unavailable.
- **A stop ends what the run had left running in the background, and is then
  confirmed.** A server the agent had started in a session of its own kept the stop
  from being confirmed, and the agent stayed unavailable. **Changed behaviour:**
  a time limit and a cancelled routine now end such a process too, not only a stop
  by a person. Processes of other runs and of earlier ones, shared terminal
  sessions and crew services are left alone.
