- ⚠️ **Behaviour change:** **Agent images use the versions in the component catalog.** Crews with outdated images may need provisioning on their next start. Compatible explicit pins and locks stay in place. Update OpenCode 1.x pins and locks before provisioning. OpenCode runs with a private server and native V2 provider configuration, preserves repeated text deltas, and surfaces V2 error messages.

- **Bedrock stream observation stays bounded:** the sidecar can forward AWS binary event streams immediately and observe Converse token metadata with a 64 KiB frame cap and CRC checks.
