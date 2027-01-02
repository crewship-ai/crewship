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
- **An agent is available again by itself after a stop nobody could confirm.** When
  a process that may belong to the run keeps a stop from being confirmed, the agent
  stays unavailable while that process works. It then stayed so until its crew was
  stopped. It is now free about half a minute after the process has ended, when no
  other agent of the crew is working.
