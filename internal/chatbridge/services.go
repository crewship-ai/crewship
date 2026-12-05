package chatbridge

// The crew-service env lookup for the chat/agent-resolve path.
//
// The services_json DECODER used to live here too, which is a large part of
// why only the chat path ever started a crew's sidecars: the code that turned
// the column into provider.CrewService entries sat inside one of the thirteen
// callers. It now lives with the crew-start contract
// (internal/crewstart.DecodeServices) and every path decodes the same way.
//
// The env_refs used to resolve against the AGENT's run credentials here. Those
// were decided for the agent's run (an LLM key as sidecar_proxy, SEALED
// allowed), so a service image chosen by whoever edits services_json received
// the agent's protected keys (security review 4, finding 1). The values now
// come from the server's crew-service decision only.

// serviceEnvLookup returns a closure over the crew-service env the server
// resolved for the crew's env_refs (chatResolveResponse.ServiceEnv). A name
// the server did not resolve is "", which DecodeServices drops.
func serviceEnvLookup(serviceEnv map[string]string) func(envVar string) string {
	return func(envVar string) string {
		return serviceEnv[envVar]
	}
}
