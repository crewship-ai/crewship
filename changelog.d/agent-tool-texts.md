- **Agents get the right advice when a Word or FigCraft change is refused.**
  An agent that tries to rewrite a Word paragraph with a picture, a field, a
  comment, a note or a tracked change is pointed to `replace_text`. When
  Crewship cannot check whether a FigCraft layer belongs to a main component,
  the agent is told to tell the person, and no longer to correct parameters
  that may be right.
