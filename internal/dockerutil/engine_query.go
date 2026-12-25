package dockerutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// A busy container engine has taken more than eight seconds to answer a query
// that normally takes milliseconds. Each attempt therefore gets a wide limit.
// Variables only so tests on real sockets do not wait that long.
var (
	engineQueryTimeout = 20 * time.Second
	engineQueryPause   = time.Second
)

const engineQueryAttempts = 3

// ErrEngineSilent means that a query stayed without any answer in every
// attempt. Asking the same engine something else would only wait as long again.
var ErrEngineSilent = errors.New("the container engine did not answer")

// QueryEngine runs a read-only engine query that a container start depends on
// and repeats it when no answer came in time. Any answer, an error included,
// is returned as it is. Cancelling ctx ends the wait at once.
func QueryEngine(ctx context.Context, what string, query func(context.Context) error) error {
	for attempt := 1; ; attempt++ {
		probe, cancel := context.WithTimeout(ctx, engineQueryTimeout)
		err := query(probe)
		missed := err != nil && (probe.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded))
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", what, ctx.Err())
		}
		if !missed {
			return err
		}
		if attempt == engineQueryAttempts {
			return fmt.Errorf("%s: %w after %d attempts; check that it is running and not overloaded: %w", what, ErrEngineSilent, attempt, err)
		}
		slog.Warn("container engine did not answer in time; asking again", "query", what, "attempt", attempt)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", what, ctx.Err())
		case <-time.After(engineQueryPause):
		}
	}
}
