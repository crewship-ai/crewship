### Fixed

- The first Word or Sheet document saved after a server start or a Craft application install no longer fails as "invalid native document" when the engine is slow to compile. The engine is now compiled before the validation deadline starts, and a validation that runs out of time is logged as such.
