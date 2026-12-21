### Fixed

- The first Word or Sheet document created or saved after a server start, a Craft application install or the live activation of a new version no longer fails as "invalid native document" while the engine compiles.
  - **Preparation in the background:** engines are prepared right after start, install and activation, one at a time, and the server is ready meanwhile.
  - **Waiting for it:** a document that needs an engine sooner waits for that same preparation, or the person reads "Preparing WordCraft… Try again in a moment." Nothing is stored, and a save keeps the draft.
  - **Validation deadline:** it starts only once the engine is ready.
  - **Logging:** each preparation's start, end, duration and any error are logged.
