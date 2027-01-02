package orchestrator

// The shell recipes for the sidecar that agents copy from their prompts.
//
// A model writes free text into these commands, so their shape has to survive
// what it writes and what it forgets:
//
//   - The body is the only heredoc, and its delimiter is quoted: quotes,
//     apostrophes, $ and backslashes arrive as written. A JSON string holds no
//     raw line break, so no text can end the heredoc early.
//   - The body is on descriptor 9 and stdin always carries the curl config. When
//     the heredoc is left out, curl has nothing to wait for: it fails, or an
//     older curl sends no body and the sidecar refuses the request. A low
//     number would not do: curl's own files can already hold it.
//   - printf is a builtin of the shell, so the token is in no process's
//     arguments.
//   - --connect-to and --noproxy send every connection of the command to the
//     sidecar, -q ignores a .curlrc, and --max-time always ends it.
const (
	sidecarCurlStart = `printf 'header = "Authorization: Bearer %s"\n' "$CREWSHIP_AGENT_TOKEN" |
  curl -q -sS --noproxy '*' --connect-to ::127.0.0.1:9119 -K - --max-time `
	// sidecarCall is a request without a JSON body; the path follows it.
	sidecarCall = sidecarCurlStart + `60 --url http://localhost:9119`
	// The same with more time, for calls that wait for an answer.
	sidecarSlowCall   = sidecarCurlStart + `150 --url http://localhost:9119`
	sidecarPersonCall = sidecarCurlStart + `620 --url http://localhost:9119`

	// sidecarBody follows the path, and the JSON and sidecarBodyEnd follow it.
	sidecarBody = ` \
  -H "Content-Type: application/json" --data-binary @/dev/fd/9 9<<'CREWSHIP_BODY'
`
	sidecarBodyEnd = `
CREWSHIP_BODY
`
)
