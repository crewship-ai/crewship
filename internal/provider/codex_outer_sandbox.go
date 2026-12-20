package provider

// CodexSandboxEvidence records that a tool-enabled Codex run executes inside
// the crew container boundary without Codex's nested sandbox. It deliberately
// contains no prompt or credential fields.
type CodexSandboxEvidence struct {
	WorkspaceID    string `json:"workspace_id"`
	CrewID         string `json:"crew_id"`
	AgentID        string `json:"agent_id"`
	RunID          string `json:"run_id"`
	Mode           string `json:"mode"`
	Status         string `json:"status"`
	Source         string `json:"source"`
	ImageID        string `json:"image_id"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
	RevisionID     string `json:"revision_id,omitempty"`
}
