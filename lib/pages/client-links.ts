import { uncertainWrite } from "@/lib/uncertain-write"
import type { ClientAppInfo, ClientData, ClientMessage } from "@/components/features/client-page/api"
import { apiFetch } from "@/lib/api-fetch"
import { randomUUIDv4 } from "@/lib/random-id"

/*
 * The members' side of client links (internal/api/pages_client_manage.go):
 * what clients see, who they are, and what they sent. The server decides who
 * may do what; a refusal comes back with its code.
 */

export interface ClientChoice { collections: Record<string, string[]>; forms: string[]; files: string[] }
export interface ApprovedRelease extends ClientChoice { release: number; version: number; approved_at: string; in_use: boolean }
/** A drawing of the App. Clients get the PDF made of it, once that is ready. */
export interface ClientDrawing {
  path: string; title: string; state: "pending" | "ready" | "refused" | "unavailable"; reason?: string
  /** Why it was refused, and the dimensions the PDF would show with another number. */
  dimensions?: { kind: string; value: string; layer?: string }[]
  /** Dimensions whose number could not be compared with the drawing. */
  unchecked_dimensions?: number
  /** What the drawing has and the PDF does not, by its kind. */
  missing?: Record<string, number>
}
/** A picture that may show where it was taken. The server can clean it, or `message` says what else to do. */
export interface ClientPicture { path: string; can_clean: boolean; /** The owner may give it to clients as it is. */ can_accept?: boolean; message?: string }
export interface ClientOffer {
  version: number
  /** The version is an App made of blocks. */
  supported: boolean
  collections: Record<string, string[]>
  forms: { id: string; title: string }[]
  files: { path: string; size: number; media_type: string; used: boolean }[]
  drawings?: ClientDrawing[]
}
export interface ClientRelease { current: ApprovedRelease | null; shared: ClientOffer }
export interface ClientPerson {
  id: string; name: string
  /** Only for the owner of the App. */
  email?: string
  state: "active" | "expired" | "revoked" | "paused"
  expires_at: string; answers_closed: boolean; has_code: boolean; devices: number; last_seen_at?: string; answers_sent_at?: string
}
export interface ClientPeople { email_configured: boolean; /** Client links are turned on in the workspace. */ links_enabled: boolean; /** Why this person may read. */ standing: "owner" | "edit" | "admin"; clients: ClientPerson[] }
export interface IssuedLink { client: ClientPerson; email: "sent" | "failed" | "not_configured" | "not_requested"; /** Given once, when it was not mailed. */ url?: string }
export interface ClientAnswers { form: string; sent: { sent_at: string; version: number; values: Record<string, unknown>; questions: { name: string; label: string }[] } }

/** What anyone with the link sees, or would see. `documents` are the paths of all files that are no pictures. */
export interface PublicLinkShows { release: number; version: number; lists: number; pictures: number; documents: string[]; /** Entries clients see that an agent wrote last. */ agent_entries?: number; /** The last refresh of a chart did not finish. */ incomplete_data?: boolean }
/** `paused`: it opens nothing while the App is archived or the workspace allows no public links. */
export interface PublicLink { enabled: boolean; state: "off" | "on" | "paused"; /** The release it shows. */ release?: number; url?: string; turned_on_at?: string; shows?: PublicLinkShows; /** Files clients get and the public does not, until the owner confirms them. */ unconfirmed?: string[] }

/** `code` left out keeps the access code there is; an empty one takes it away. */
export interface LinkTerms { expires_in_days: number; code?: string; send_email: boolean }

export class ClientLinksError extends Error {
  constructor(message: string, readonly status: number, readonly code: string, readonly emails: string[] = [], readonly drawings: ClientDrawing[] = [], readonly pictures: ClientPicture[] = []) { super(message) }
}

export interface AppPlace { workspaceId: string; slug: string }
const isRecord = (value: unknown): value is Record<string, unknown> => Boolean(value) && typeof value === "object" && !Array.isArray(value)

async function ask<T>({ workspaceId, slug }: AppPlace, path: string, method = "GET", body?: unknown, signal?: AbortSignal): Promise<T> {
  const query = new URLSearchParams({ workspace_id: workspaceId })
  const response = await apiFetch(`/api/v1/pages/${encodeURIComponent(slug)}/artifact/${path}${path.includes("?") ? "&" : "?"}${query}`, {
    method, cache: "no-store", signal, ...(body !== undefined && { headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) }),
  })
  const answer: unknown = await response.json().catch(() => null)
  if (response.ok && isRecord(answer)) return answer as T
  const text = (name: string) => isRecord(answer) && typeof answer[name] === "string" ? answer[name] as string : ""
  throw new ClientLinksError(text("error") || text("detail"), response.ok ? 502 : response.status, text("code"), isRecord(answer) && Array.isArray(answer.emails) ? answer.emails.map(String) : [],
    isRecord(answer) && Array.isArray(answer.drawings) ? answer.drawings.filter(isRecord) as unknown as ClientDrawing[] : [],
    isRecord(answer) && Array.isArray(answer.pictures) ? answer.pictures.filter(isRecord) as unknown as ClientPicture[] : [])
}
const one = (client: string) => `client-links/${encodeURIComponent(client)}`

export const readRelease = (at: AppPlace, signal?: AbortSignal) => ask<ClientRelease>(at, "client-release", "GET", undefined, signal)
/** What a choice keeps from clients: blocks their App does not have, and files it names although they are not approved. */
export interface NotSeen { blocks: { title: string; type: string; screen: string; reason: string }[]; files: string[] }
export interface ClientPreview { app: ClientAppInfo; data: ClientData; not_seen: NotSeen }

/** `clean` agrees to a new shared version whose pictures no longer say where they were taken. `accepted` are files that can't be cleaned and go to clients as they are. */
export const approveRelease = (at: AppPlace, base: number, version: number, choice: ClientChoice, clean = false, accepted: readonly string[] = []) => ask<ClientRelease>(at, "client-release", "PUT", { base_release: base, version, ...choice, ...(clean && { remove_location: true }), ...(accepted.length > 0 && { accept_location: accepted }) })
export const previewRelease = (at: AppPlace, version: number, choice: ClientChoice, signal?: AbortSignal) => ask<ClientPreview>(at, "client-preview", "POST", { version, ...choice }, signal)
export const readPeople = (at: AppPlace, signal?: AbortSignal) => ask<ClientPeople>(at, "client-links", "GET", undefined, signal)
export const addPeople = (at: AppPlace, clients: { email: string; name: string }[], terms: LinkTerms) => ask<{ links: IssuedLink[] }>(at, "client-links", "POST", { clients, ...terms })
export const renewLink = (at: AppPlace, client: string, terms: LinkTerms) => ask<{ links: IssuedLink[] }>(at, `${one(client)}/renew`, "POST", terms)
export const closeAnswers = (at: AppPlace, client: string, closed: boolean) => ask<ClientPerson>(at, one(client), "PATCH", { answers_closed: closed })
export const revokeLink = (at: AppPlace, client: string) => ask<ClientPerson>(at, one(client), "DELETE")
export const eraseClient = (at: AppPlace, client: string) => ask<{ erased: boolean }>(at, `${one(client)}/data`, "DELETE")
export const readSent = (at: AppPlace, client: string, signal?: AbortSignal) => ask<{ answers: ClientAnswers[] }>(at, `answers?client=${encodeURIComponent(client)}`, "GET", undefined, signal)
export const readThread = (at: AppPlace, client: string, signal?: AbortSignal) => ask<{ messages: ClientMessage[] }>(at, `${one(client)}/messages`, "GET", undefined, signal)
export const writeToClient = (at: AppPlace, client: string, body: string, key: string) => ask<{ sent: boolean }>(at, `${one(client)}/messages`, "POST", { key, body })
export const readPublicLink = (at: AppPlace, signal?: AbortSignal) => ask<PublicLink>(at, "public-link", "GET", undefined, signal)
/** `release` is the one the owner was asked about; another one is refused. `accepted` are files anyone may get although they can show where they were made. */
export const turnOnPublicLink = (at: AppPlace, release: number, accepted: readonly string[] = []) => ask<PublicLink>(at, "public-link", "PUT", { release, ...(accepted.length > 0 && { accept_location: accepted }) })
export const turnOffPublicLink = (at: AppPlace) => ask<PublicLink>(at, "public-link", "DELETE")
export const messageKey = randomUUIDv4

/** What went wrong, for the person who shares. `nothing` says what did not happen. */
export function clientLinkMessage(error: unknown) {
  return uncertainWrite(error)
    ? "We couldn’t confirm whether a link was made. Check the client list. Issuing another link for the same client will invalidate the previous link."
    : linksMessage(error, "No link was made.")
}

export function linksMessage(error: unknown, nothing: string): string {
  if (!(error instanceof ClientLinksError)) return `${nothing} Check your connection and try again.`
  switch (error.code) {
    case "client_app_private": return "Share the App with the workspace first. Clients can’t open a private App or one without a shared version."
    case "client_app_archived": return "This App is archived, so clients can’t open it. Restore it from the archive first."
    case "client_app_unsupported": return "Only an App made of blocks can be opened by clients."
    case "client_data_refreshing": return `${nothing} The data of a chart in this App is being refreshed right now. Try again in a while.`
    case "client_release_missing": return "Review and approve what clients see first."
    case "client_release_changed": return "The shared version or the approved choice has changed meanwhile. Check it again; nothing was approved."
    case "client_drawings_not_ready": return "Nothing was approved: a drawing is not ready for clients."
    case "client_pictures_location": return "Nothing was approved: these files can show clients where they were made."
    case "client_newer_version": return "Nothing was approved: the App has a newer version that is not shared yet, and clean copies would go into a version of their own. Share the newer version and approve it, or restore the shared one first."
    case "public_links_disabled": return "Public links are turned off in this workspace."
    case "public_link_nothing": return "Nothing was made public. This App has only forms, and a public link leaves them out."
    case "public_link_changed": return "Nothing was made public. Another version was approved meanwhile; look at what people would see and try again."
    case "public_link_pictures": {
      const named = (list: readonly ClientPicture[]) => list.map(picture => picture.path).join(", ")
      const clean = error.pictures.filter(picture => picture.can_clean), stuck = error.pictures.filter(picture => !picture.can_clean && !picture.can_accept)
      return ["Nothing was made public. Some files can show where they were made.",
        clean.length > 0 && `Approve what clients see again and remove the location of ${named(clean)} there.`,
        ...stuck.map(picture => `${picture.path}: ${picture.message ?? "The location can’t be removed here."}`),
        stuck.length > 0 && "Approve what clients see again without that, or replace it in the App.",
        error.pictures.some(picture => picture.can_accept) && "Confirm the others below."].filter(Boolean).join(" ")
    }
    case "public_link_sign_in": return "Nothing was changed. Only the owner, signed in to the web, can decide what anyone with the link sees."
    case "client_code_choice": return "The access code ended with the revoked link. Choose a new code, or a link without one."
    case "client_unknown": return "This client was deleted meanwhile."
    case "client_links_disabled": return "Client links are turned off in this workspace."
    case "client_limit": return "Too many links at once. Wait a while before you send more."
    case "client_messages_full": return "Not sent. There is no room for more messages with this client."
    case "client_exists": return `Already on the list: ${error.emails.join(", ")}. Nobody was added. Use New link in the list below for them.`
  }
  if (error.status === 403) return `${nothing} Only the owner of the App can do this; revoking and deleting also works for an administrator.`
  return error.status < 500 && error.message ? error.message : `${nothing} Try again.`
}

export interface ShownLink { url: string; warning: string }
/** The address to copy. Without a public address on the server it is only a path, completed with the one open now. */
export function shownLink(url: string, origin: string): ShownLink {
  const whole = new URL(url, origin)
  return {
    url: whole.href,
    warning: whole.protocol !== "https:" ? "This server has no HTTPS address, so clients can’t open this link. Ask your administrator to set one up."
      : url.startsWith("/") ? "The server has no public address set, so this link uses the one you have open now. Check that your client can reach it." : "",
  }
}
