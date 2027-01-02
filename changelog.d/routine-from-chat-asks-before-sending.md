- **An agent can start a routine from a chat again.** Such a routine could not find
  its own agents and failed. It now asks the person behind the chat before an
  agent, an address or other people get text from it.
- ⚠️ **Behaviour change: only an Owner, Admin or Manager can agree to send text from
  a chat on.** When somebody else asked for the routine, it fails at the step that
  would send the text and says so. Nothing is sent and nobody is left waiting.
  Routines that send no text from the chat run as before.
