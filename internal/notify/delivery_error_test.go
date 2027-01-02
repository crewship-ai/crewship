package notify

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type refusingTransport struct{ err error }

func (t refusingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// A failed send is logged, journaled, stored on the delivery and returned to
// the caller, an agent included. None of them may learn the address: whoever
// has a webhook URL can post to it.
func TestDeliveryErrorKeepsDestinationSecret(t *testing.T) {
	refused := errors.New("connection refused")
	defer SetWebhookTransportForTesting(refusingTransport{refused})()
	const path = "/services/T0/path-secret-1?key=query-secret-2"
	d := NewDispatcher(nil, nil, nil, nil)
	d.maxAttempts = 1
	ch := Channel{ID: "c1", Type: ChannelWebhook, URL: "https://hooks.example.com" + path, Secret: "signing-secret-3"}

	for name, err := range map[string]error{
		"run event": d.DispatchOne(context.Background(), ch, NotificationEvent{Type: EventRunCompleted}),
		"category":  d.DeliverCategoryMessage(context.Background(), ch, CategoryMessage{Title: "t"}),
	} {
		if err == nil {
			t.Fatalf("%s: send unexpectedly worked", name)
		}
		if strings.Contains(err.Error(), "secret-") {
			t.Errorf("%s: error carries the address: %v", name, err)
		}
		if !strings.Contains(err.Error(), "hooks.example.com") || !errors.Is(err, refused) {
			t.Errorf("%s: error lost its host or cause: %v", name, err)
		}
	}
}
