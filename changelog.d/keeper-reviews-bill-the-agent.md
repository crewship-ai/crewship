- ⚠️ **Behaviour change: the Keeper's reviews of tool calls, skills, memory and
  learned lessons use the verdict of the model again.** A review passed the name
  of the agent where its ID belongs, the cost could not be recorded, and the
  verdict was replaced by "needs a person". A review now allows, warns or denies
  as the model decided, and its cost appears with the crew or the agent. When the
  model cannot be reached, a person is still asked.
- **A review names the agent it is about.** The record, the inbox item and the
  model get the agent and the crew as they are stored, not as the request calls
  them, and an agent of another crew is not taken over from a request.
- **The behavior mode "block" says what it does.** The settings call it "Flag
  denials (agent continues)". A denied tool call becomes a blocking inbox item at
  Strict and Guided, and only a record at Trusted. It has already run and the next
  one is not held, so nothing says any more that the agent is stopped. The value in
  the API and the CLI is still `block`.
