package chataudience

import "strings"

// ReplyInboxReadSQL holds an "agent replied" item of inbox_items to the chat it
// previews: only its recipient, and only while they may read that chat, as
// CanReadInWorkspace decides. Every other item passes.
//
// The key of the item is chat_reply_<chat>_<recipient>. With the recipient
// known it names exactly one chat, for old items as for new ones. An item whose
// key, recipient and payload do not agree belongs to no chat and is not shown.
// Arguments: ReplyInboxReadArgs.
var ReplyInboxReadSQL = `NOT (inbox_items.kind='message' AND substr(inbox_items.source_id,1,11)='chat_reply_') OR EXISTS (
 SELECT 1 FROM chats c WHERE c.id=substr(inbox_items.source_id,12,length(inbox_items.source_id)-12-length(inbox_items.target_user_id))
 AND c.workspace_id=inbox_items.workspace_id AND inbox_items.target_user_id=?
 AND inbox_items.source_id='chat_reply_'||c.id||'_'||inbox_items.target_user_id
 AND CASE WHEN json_valid(inbox_items.payload_json) THEN json_extract(inbox_items.payload_json,'$.chat_id') IS c.id ELSE 0 END
 AND (` + visibleOfManySQL + `))`

// visibleOfManySQL is VisibleSQL for a query that meets many chats. The agents a
// guest may talk to are the same for all of them, so they are read once.
var visibleOfManySQL = strings.Replace(VisibleSQL, guestAgentSQL, `(wm.id, c.agent_id) IN (
	    SELECT g.member_id, g.agent_id FROM workspace_members guest JOIN live_access_grants g ON g.member_id = guest.id
	    WHERE guest.user_id = ? AND g.resource_kind = 'agent' AND g.operation = 'chat')`, 1)

// ReplyInboxReadArgs supplies the parameters of ReplyInboxReadSQL.
func ReplyInboxReadArgs(userID string) []any {
	return append([]any{userID, userID}, Args(userID)...)
}
