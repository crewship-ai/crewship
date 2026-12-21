### Fixed

- `crewship crew network` changes no longer print "saved" for a change that is about to take effect: the command waits up to 20 seconds for the server to apply it and prints the real state. The state that read "applies when the crew next starts" now says the change is in effect because no crew work is running.
- `crewship crew network access <crew> hosts` with no allowed host now explains that Selected hosts needs a host, instead of printing an unchanged state. `access open` names the allowed hosts it removes and how to add them back.
- `crewship inbox list` shows the sites agents asked for that you can approve, as the web Inbox does.
- A proxy refusal tells the agent in plain words that the crew's network policy blocked the host, and the agent instructions explain curl's "CONNECT tunnel failed, response 403".
