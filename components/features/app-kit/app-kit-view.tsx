"use client"

import type { ArtifactFile } from "@/components/features/chat/artifact-context/projects/types"
import type { VersionFilesSource } from "@/components/features/chat/artifact-context/viewer/use-version-files"
import type { App, AppCheck } from "@/lib/pages/app-kit/check"
import { AppFrame, type AppFrameProps } from "./app-frame"
import { useAddFile } from "./add-file"
import { useMemberSource, type NextVersion } from "./member-source"

export interface AppKitViewProps extends Omit<AppFrameProps, "app" | "source"> {
  /** checkApp of `files`; an App is never drawn from a file that was not checked. */
  /** Guests can read attached files, but have no access to live data or actions. */
  guest?: boolean
  check: AppCheck
  pageId: string
  files: ArtifactFile[]
  /** The version on screen and the files attached to it. */
  source: VersionFilesSource
  /** The version that waits until the person is done in this one. */
  next?: NextVersion
}

/** An App as a member of the workspace opens it. */
export default function AppKitView({ check, ...props }: AppKitViewProps) {
  if (check.app) return <MemberApp {...props} app={check.app} />
  return <div role="alert" data-app-refused={check.newer ? "newer" : "invalid"} className="grid content-start gap-2 p-6 text-sm">
    <h2 className="font-semibold">{check.newer ? "This App needs a newer Crewship" : "This App cannot be shown"}</h2>
    <p className="max-w-prose text-muted-foreground">{check.newer
      ? "It was made for a later version of the App format. Update Crewship to open it."
      : "Its app.json is not valid. Ask the agent to run the check and save a corrected version."}</p>
    {check.problems.some(Boolean) && <p className="font-mono text-xs text-muted-foreground">{check.problems.filter(Boolean).slice(0, 5).join(", ")}</p>}
  </div>
}

function MemberApp({ pageId, files, source, guest, next, ...props }: Omit<AppKitViewProps, "check"> & { app: App }) {
  const member = useMemberSource(source, pageId, files, props.app, guest, next)
  return <AppFrame {...props} source={member} adding={useAddFile({ ...props, source: member })} />
}
