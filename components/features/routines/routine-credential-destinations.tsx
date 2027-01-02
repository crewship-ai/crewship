"use client"

import {
  credentialLabel,
  destinationLabel,
  type RoutineCredentialDestination,
} from "@/lib/routine-credential-destinations"

/**
 * The http credential steps an approval covers: each step's destination and
 * the credential it would send. Shown before approve or enable, so the
 * approver sees exactly what they approve (security review 5, #4).
 */
export function RoutineCredentialDestinations({ destinations }: { destinations: RoutineCredentialDestination[] }) {
  if (destinations.length === 0) return null
  return (
    <div data-testid="routine-credential-destinations" className="flex flex-col gap-1 text-label">
      <p className="text-muted-foreground">Approving also lets these steps send a credential:</p>
      <ul className="flex flex-col gap-1">
        {destinations.map((d) => (
          <li key={d.step_id} className="break-words">
            <span className="font-medium">{credentialLabel(d)}</span>
            {" → "}
            <span className="font-mono">{destinationLabel(d)}</span>
            <span className="text-muted-foreground"> · step {d.step_id}</span>
          </li>
        ))}
      </ul>
    </div>
  )
}
