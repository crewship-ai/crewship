- ⚠️ **Behaviour change** — **Agents run without a time limit unless you set one.** An agent
  used to be stopped after 30 minutes when nobody had chosen a limit. Now it works until it is
  done or somebody stops it. Agents whose limit was exactly 30 minutes, the old default, are
  switched to no limit by the upgrade; any other limit stays as you set it. To keep a limit,
  set it on the agent: `crewship agent update <agent> --timeout 1800` (`0` means no limit).
  A step of a routine still ends after 30 minutes when neither the step nor its agent has a
  limit; give the step a longer one if it needs it. Stop, cancelling, signing out and lost permissions still end a run at once, and spending
  limits are unchanged.
- **Long background work is no longer cut off by its length.** A mission was marked failed after
  two hours, and a background Claude Code run ended after 50 turns (a scheduled agent after 20).
  Neither has a limit now. A step of a routine keeps its 20 turns.
- **An agent that repeats one tool call is no longer stopped.** A background run ended after five
  identical calls in a row, which also hit agents that were only checking on a job. Crewship now
  writes a warning to the log and the journal and leaves the agent at work.
- **A backup waits for an agent that works for a long time.** An agent at work for more than an
  hour past its limit no longer counted as working, and a backup could run over it. The reason a
  backup waits now names the agent that has worked the longest.
