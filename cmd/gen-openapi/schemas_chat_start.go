package main

// chatStartSchemaCatalog documents the first send of a new agent chat
// (chat v5, B10): one idempotent step keyed by the client's request id.
// The body is JSON, or multipart/form-data when it carries files; both take
// the same fields. In multipart, `send` is the string "true" or "1" and
// `metadata` is a JSON object as text. `queue_if_busy` is "true" or "1".
func chatStartSchemaCatalog() (map[string]DomainSchema, map[string]any) {
	str := func() map[string]any { return map[string]any{"type": "string"} }
	obj := func(props map[string]any, required ...string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": required}
	}
	request := obj(map[string]any{
		"client_request_id": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9_-]{8,128}$", "description": "Idempotency key for this first send. Every request with it continues the same chat."},
		"content":           map[string]any{"type": "string", "maxLength": 262144, "description": "The first message. Required when send is true."},
		"send":              map[string]any{"type": "boolean", "description": "False stores files and creates the chat; true sends the message once."},
		"queue_if_busy":     map[string]any{"type": "boolean", "description": "When the agent is busy with another run, accept the message into the new chat's queue and answer 202 state queued with item_id. Without it a busy agent keeps the message as not run or answers 409 agent_busy."},
		"client_message_id": map[string]any{"type": "string", "pattern": "^[A-Za-z0-9._:-]{1,128}$", "description": "The sender's own id for this message (send_message.client_message_id); defaults to client_request_id. The server accepts an id at most once per chat and sender and remembers it for at least 30 days: a repeat answers the original (duplicate true) and sends nothing."},
		"metadata":          map[string]any{"type": "object", "additionalProperties": true, "description": "Message metadata, validated like a socket send's."},
		"file":              map[string]any{"type": "array", "maxItems": 8, "items": map[string]any{"type": "string", "format": "binary"}, "description": "Files stored on the chat (multipart only)."},
	}, "client_request_id")
	storage := map[string]any{"type": "string", "enum": []string{"output", "blob"}, "description": "Where the bytes are: blob (outside every container; the agent reads it by id) or output (a file in the agent's tree, uploaded before the blob store)."}
	attachment := obj(map[string]any{"id": str(), "filename": str(), "size": map[string]any{"type": "integer"}, "path": str(),
		"agent_path": map[string]any{"type": "string", "description": "Absolute path inside the crew container; empty for a blob attachment."},
		"storage":    storage}, "id", "filename", "size", "path", "agent_path", "storage")
	response := obj(map[string]any{
		"chat_id":     str(),
		"message_id":  str(),
		"state":       map[string]any{"type": "string", "enum": []string{"prepared", "sent", "not_run", "sending", "queued"}},
		"item_id":     map[string]any{"type": "string", "description": "The chat queue item of a queued first message (state queued, 202). A retry with the same key answers the same item."},
		"replayed":    map[string]any{"type": "boolean"},
		"duplicate":   map[string]any{"type": "boolean", "description": "True when the send repeated a client_message_id the server had already accepted in this chat (safe retry): nothing was sent now; message_id or item_id name the original. A repeat of an original removed from the queue answers 409 queued_removed, and one still being admitted 409 in_progress."},
		"attachments": map[string]any{"type": "array", "items": map[string]any{"$ref": "#/components/schemas/ChatStartAttachment"}},
	}, "chat_id", "state", "replayed", "attachments")
	route := DomainSchema{
		Request:         map[string]any{"$ref": "#/components/schemas/ChatStartRequest"},
		RequestRequired: true,
		RequestMedia:    []string{"application/json", "multipart/form-data"},
		Response:        map[string]any{"$ref": "#/components/schemas/ChatStartResult"},
	}
	return map[string]DomainSchema{"POST /api/v1/agents/{agentId}/chats/start": route},
		map[string]any{"ChatStartRequest": request, "ChatStartResult": response, "ChatStartAttachment": attachment}
}
