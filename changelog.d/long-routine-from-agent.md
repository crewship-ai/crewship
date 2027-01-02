- **A routine an agent starts may take longer than 15 seconds.** It used to be
  cancelled when the agent's call ran out of time, sometimes after it had already
  sent something. Now it goes on: the agent gets the ID of the run after about
  ten seconds and asks for the result. A repeated call returns the same run
  instead of starting another one. Stopping the agent still stops the routine.
