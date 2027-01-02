package chataudience

// A session stands while it is not revoked, or while the one that replaced it
// in the same browser for the same person stands. Put the session ID after
// SessionStands, the person after SessionStandsFor, and close with
// SessionStandsEnd. Only work already started may use this; a replaced session
// signs nobody in. The chain is short of endless: one link for each sign-in.
const (
	SessionStands = `EXISTS(WITH RECURSIVE later(user_id,revoked_at,revoked_reason,replaced_by,n) AS (
 SELECT began.user_id,began.revoked_at,began.revoked_reason,began.replaced_by,0 FROM user_sessions began WHERE began.id=`
	SessionStandsFor = ` AND began.user_id=`
	SessionStandsEnd = `
 UNION ALL SELECT newer.user_id,newer.revoked_at,newer.revoked_reason,newer.replaced_by,later.n+1 FROM later JOIN user_sessions newer ON newer.id=later.replaced_by AND newer.user_id=later.user_id
 WHERE later.revoked_at IS NOT NULL AND later.revoked_reason='new_sign_in' AND later.n<64)
 SELECT 1 FROM later WHERE revoked_at IS NULL)`
)
