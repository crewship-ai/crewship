package notify

import (
	"errors"
	"net/url"
	"strings"
)

// deliveryError is a failed send whose text is safe to log, journal, store and
// return. net/http puts the whole request URL in its errors, and a webhook URL
// (or a chat service's) is itself the secret that lets anyone post.
type deliveryError struct {
	text string
	err  error
}

func (e *deliveryError) Error() string { return e.text }
func (e *deliveryError) Unwrap() error { return e.err }

// redactDeliveryError keeps the reason and the destination's host and drops the
// rest of the destination and the channel's secret.
func redactDeliveryError(ch Channel, err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	var ue *url.Error
	if errors.As(err, &ue) {
		text = replaceURL(text, ue.URL)
	}
	text = replaceURL(text, ch.URL)
	if ch.Type == ChannelShoutrrr {
		text = replaceURL(text, ServiceURLForDelivery(ch.Secret))
	}
	// A shorter value is no usable signing secret and would shred the text.
	if len(ch.Secret) >= 8 {
		text = strings.ReplaceAll(text, ch.Secret, "[REDACTED]")
	}
	text = ScrubText(text)
	if text == err.Error() {
		return err
	}
	return &deliveryError{text: text, err: err}
}

func replaceURL(text, raw string) string {
	if raw == "" {
		return text
	}
	short := "[REDACTED]"
	if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		if u.Path == "" && u.RawQuery == "" && u.User == nil && u.Fragment == "" {
			return text
		}
		short = u.Scheme + "://" + u.Host + "/[REDACTED]"
	}
	return strings.ReplaceAll(text, raw, short)
}
