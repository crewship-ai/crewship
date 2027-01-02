package main

// The official image and a minimal host have no time zone files. Without them
// every zone but UTC is refused, so the binary brings its own.
import _ "time/tzdata"
