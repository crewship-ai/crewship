- **A server with `CREWSHIP_MOORING_ENABLED=true` and no Mooring runtime did not
  start.** Published releases do not include that runtime, so the setting took the
  whole server down. It now starts with live co-editing off, logs a warning, and
  Admin › Artifacts and `crewship admin instance applications` say why. A runtime
  that is present but fails verification still stops startup.
