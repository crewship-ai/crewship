- **A request for a credential no longer gets stuck when nobody may approve it.**
  Where a second approver is required, everybody who may decide a request can now
  reject it, also the person who created the agent, and also when the agent has no
  recorded creator. Until now such a request could not be closed at all.
- ⚠️ **Behaviour change:** **The second approver is really a second person.** The approval is now refused also
  to the person who started the run, and to whoever set up or last changed the
  schedule, webhook or automation that started it. Keeper requests follow the same
  rule as escalations. Crewship stores these people when the agent asks and checks
  them together with the decision.
  **After the upgrade, where a second approver is required,** requests that are
  already waiting can only be rejected and asked again, and so can requests from a
  schedule, webhook or automation until you save it again, even without a change.
- **An Owner or Admin can set who is responsible for an agent's approvals.** Hired
  agents and some older ones have no recorded creator, so nobody could approve what
  they asked for. Set the person on the agent's **Settings** tab or with
  `crewship agent approval-owner set`. It gives that person no right to the agent.
  Agents from the initial setup, a crew proposal or a crew template now record the
  person who made them.
- **The notice about a second approver says what you can do.** It says who cannot
  approve the request, leads to the agent's settings when nobody answers for the
  agent, tells the only Owner of a workspace whom to invite, and warns also when the
  level comes from the folder of the credential.
