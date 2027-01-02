- **Stop works on the first message of a new crew.** A message that had waited for
  the crew's environment to be built could not be stopped: the agent worked on to
  its end. Stop now ends it like any other reply, and the chat no longer keeps
  showing the agent as working after the agent itself was stopped.
  Pressed while the environment is still being built, Stop withdraws the message, and
  the chat shows it as stopped. The build goes on.
  A message refused because the crew has no free place stays refused. It no longer
  starts by itself after the person was asked to send it again.
