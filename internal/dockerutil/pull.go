package dockerutil

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// ImagePuller is the part of the engine's client that PullImage needs.
type ImagePuller interface {
	ImagePull(ctx context.Context, ref string, options client.ImagePullOptions) (client.ImagePullResponse, error)
}

// PullError is a pull that the engine answered and could not do. An engine that
// was not reached is not one. Its text goes to logs and records of many callers,
// so it leaves out what may give access: the query of an address, which signs a
// download, and a name and password in front of a host.
type PullError struct{ cause error }

var (
	addressQuery = regexp.MustCompile(`(https?://[^\s"'?]+)\?[^\s"']*`)
	addressLogin = regexp.MustCompile(`(https?://)[^\s"'/?@]+@`)
)

func (e *PullError) Error() string {
	return addressLogin.ReplaceAllString(addressQuery.ReplaceAllString(e.cause.Error(), "$1"), "$1")
}
func (e *PullError) Unwrap() error { return e.cause }

// pullRetryDelay is the pause before the only second attempt.
var pullRetryDelay = time.Second

// brokenPull matches what an engine says of a download that broke off, beyond
// what setupfail knows from build tools. A limit of the registry and a refusal
// are not among them: asking again at once does not help.
var brokenPull = regexp.MustCompile(`(?i)connection reset by peer|request canceled while waiting for connection|Client\.Timeout exceeded|unexpected (HTTP )?status(?: code)?:? (?:from \S+ request to \S+ )?5\d\d`)

// PullImage pulls ref and returns once the image is there. The engine accepts a
// pull before it asks the registry, so most failures arrive within the answer.
// A download that broke off is tried once more.
func PullImage(ctx context.Context, puller ImagePuller, ref string, logger *slog.Logger) error {
	err := pullOnce(ctx, puller, ref)
	var failed *PullError
	if !errors.As(err, &failed) || !setupfail.IsTransient(err) && !brokenPull.MatchString(err.Error()) {
		return err
	}
	// Only the kind: the text can hold a signed address of the registry.
	logger.Warn("image pull broke off; trying once more", "image", ref, "kind", setupfail.From(err).Kind)
	select {
	case <-ctx.Done():
		return err
	case <-time.After(pullRetryDelay):
	}
	return pullOnce(ctx, puller, ref)
}

func pullOnce(ctx context.Context, puller ImagePuller, ref string) error {
	answer, err := puller.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err == nil {
		defer answer.Close()
		err = pullOutcome(answer)
	}
	if err == nil || client.IsErrConnectionFailed(err) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &PullError{cause: err}
}

// pullOutcome reads the progress to its end, which the engine needs to finish,
// and returns the failure it tells of. Docker sends errorDetail and error, and
// an engine that only speaks its API may send just one of them.
func pullOutcome(progress io.Reader) error {
	messages := json.NewDecoder(progress)
	for {
		var message struct {
			Error  string `json:"error"`
			Detail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := messages.Decode(&message); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		switch {
		case message.Detail != nil && message.Detail.Message != "":
			return errors.New(message.Detail.Message)
		case message.Error != "":
			return errors.New(message.Error)
		case message.Detail != nil:
			return errors.New("the engine reported a failed pull without a reason")
		}
	}
}
