package ws

import (
	"encoding/json"
	"testing"
)

type switchableHandler struct {
	*reservingHandler
	on bool
}

func (h switchableHandler) DeduplicatesSends() bool { return h.on }

// The client repeats an unconfirmed send by itself only after this promise,
// so a server that would save the repeat again must not make it.
func TestPongPromisesDedupeOnlyWhenTheHandlerDeduplicates(t *testing.T) {
	const promise = `{"client_message_id_dedupe":true}`
	for name, tc := range map[string]struct {
		handler ChatHandler
		want    string
	}{
		"no handler":                       {nil, "null"},
		"handler without reservations":     {stubChatHandlerFunc(func() error { return nil }), "null"},
		"handler with reservations":        {&reservingHandler{}, promise},
		"reservations switched off":        {switchableHandler{&reservingHandler{}, false}, "null"},
		"reservations explicitly switched": {switchableHandler{&reservingHandler{}, true}, promise},
	} {
		t.Run(name, func(t *testing.T) {
			var got struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal((&Hub{chatHandler: tc.handler}).pong(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Type != "pong" || string(got.Payload) != tc.want {
				t.Errorf("pong = %s %s, want payload %s", got.Type, got.Payload, tc.want)
			}
		})
	}
}
