/**
 * What approving or enabling a routine approves (security review 5, #4).
 *
 * The routine detail lists, for an OWNER/ADMIN, each http step that sends a
 * vault credential: where it sends it and which credential it would send
 * now. Approve and enable send the credential ids back as
 * expected_credential_ids, so the server binds exactly the credentials shown
 * and answers 409 when a step would now send another one.
 */

export interface RoutineCredentialDestination {
  step_id: string
  url: string
  origin?: string
  templated_origin?: boolean
  credential_type: string
  inject_as?: string
  credential_id?: string
  credential_name?: string
}

/** Reads credential_destinations from a routine detail or a 409 body. */
export function readCredentialDestinations(value: unknown): RoutineCredentialDestination[] {
  if (!value || typeof value !== "object") return []
  const list = (value as { credential_destinations?: unknown }).credential_destinations
  if (!Array.isArray(list)) return []
  return list.filter(
    (d): d is RoutineCredentialDestination =>
      !!d && typeof d === "object" && typeof (d as { step_id?: unknown }).step_id === "string",
  )
}

/** The approve/enable body for the version and the credentials shown. */
export function reviewedApprovalBody(
  definitionHash: string,
  destinations: RoutineCredentialDestination[],
): { expected_definition_hash: string; expected_credential_ids?: string[] } {
  if (destinations.length === 0) return { expected_definition_hash: definitionHash }
  return {
    expected_definition_hash: definitionHash,
    expected_credential_ids: destinations.map((d) => d.credential_id ?? ""),
  }
}

/** Where the step sends the credential, in words. */
export function destinationLabel(d: RoutineCredentialDestination): string {
  if (d.templated_origin || !d.origin) return "a host a template chooses (needs the credential's approved hosts)"
  return d.origin
}

/** Which credential the step would send, in words. */
export function credentialLabel(d: RoutineCredentialDestination): string {
  if (!d.credential_id) return `no ${d.credential_type} credential yet (not approved)`
  return `${d.credential_name || d.credential_id} (${d.credential_type})`
}
