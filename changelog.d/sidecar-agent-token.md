- **Calls to the crew's local address need the calling agent's token.** `/results`, `/standup`, `/mission/{id}`, `/connections`, `/crew-connections`, `/crews`, `/credentials`, `/manifest`, `/spawn`, `/crew/create`, `/agent/create`, `/skills/author` and `/skills/generate` on `localhost:9119` answer 403 without it. Built-in instructions already send it. **Check your own prompts and scripts.**

  Before:

  ```bash
  curl -s http://localhost:9119/results/<assignment_id>
  ```

  After:

  ```bash
  curl -s http://localhost:9119/results/<assignment_id> -K /dev/fd/3 3<<AUTH
  header = "Authorization: Bearer $CREWSHIP_AGENT_TOKEN"
  AUTH
  ```

  A call that needs the change answers `unrecognized agent token` and names the variable to send. A routine's script has no agent token. It can still read `/crews/telemetry` and post to `/page-webhooks/{token}`.
- **An agent sees what concerns it.** `/crews` lists its own crew and the crews connected with it. `/crews/telemetry` reports its own crew only. **A page or a script that showed all crews from one crew now needs one collector in each.** `/credentials` lists what is assigned to the calling agent, without account names. `/results` and `/mission/{id}` answer 404 for work that came from a chat the agent's person cannot read.
- **Changes need a named agent on the server too.** A crew that still runs a sidecar from an older version keeps its shared reads. Creating crews and agents, hiring, proposing skills and sending files to another crew are refused until its running work ends and the crew starts again.
