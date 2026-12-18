import catalog from "@/config/base-images.json"
import type { IconType } from "react-icons"
import {
  SiAlpinelinux,
  SiDebian,
  SiGo,
  SiNodedotjs,
  SiOpenjdk,
  SiPython,
  SiRust,
  SiUbuntu,
} from "react-icons/si"
import { Boxes } from "lucide-react"

// Pure data + serialization helpers for the runtime configuration UI.
// CategoryFilter / BASE_IMAGES / CATEGORY_LABELS describe the catalog;
// parse/build helpers are the only place that knows the
// devcontainer.json + mise.toml-as-JSON shapes. Extracted from
// runtime-config.tsx for readability.

type CategoryFilter = "all" | "languages" | "tools" | "cloud" | "databases"


const CATEGORY_LABELS: Record<string, string> = {
  languages: "Languages",
  tools: "Tools",
  cloud: "Cloud",
  databases: "Databases",
}

const CATEGORY_FILTERS: CategoryFilter[] = ["all", "languages", "tools", "cloud", "databases"]


const BASE_IMAGE_ICONS: Record<string, IconType> = {
  node: SiNodedotjs,
  debian: SiDebian,
  ubuntu: SiUbuntu,
  python: SiPython,
  go: SiGo,
  rust: SiRust,
  java: SiOpenjdk,
  alpine: SiAlpinelinux,
}

const baseImageRows: Array<{
  image: string
  label: string
  description: string
  colorKey?: string
  recommended?: boolean
}> = catalog

const BASE_IMAGES = baseImageRows.map(({ image, label, description, recommended, colorKey }) => ({
  value: image,
  label: recommended ? label + " — recommended" : label,
  description,
  icon: (colorKey && BASE_IMAGE_ICONS[colorKey]) || Boxes,
  colorKey,
  recommended,
}))

// ---- Helpers --------------------------------------------------------------

/** The image a brand-new crew starts on before anyone has picked a base
 *  image — what parseDevcontainerFull's `empty` fallback below returns.
 *  It is not one of BASE_IMAGES' full registry paths, but it is still the
 *  catalogue's default, not an operator-typed custom image. */
export const DEFAULT_BASE_IMAGE = "debian:bookworm-slim"

/** True when `image` needs the free-text "custom image" escape hatch rather
 *  than the BASE_IMAGES catalogue — i.e. it is neither a cataloged entry nor
 *  the DEFAULT_BASE_IMAGE placeholder a fresh crew starts on.
 *
 *  Kept as the one place that answers this so the initial-mount state, the
 *  external-value sync effect and the raw-JSON-apply path can't drift out of
 *  agreement the way they did before: the sync effect re-derived the
 *  same check without the DEFAULT_BASE_IMAGE exception, so it flipped a
 *  freshly-opened New crew into custom mode a frame after mount and the
 *  catalogue never appeared. */
export function isCustomBaseImage(image: string): boolean {
  return image !== DEFAULT_BASE_IMAGE && !BASE_IMAGES.some((b) => b.value === image)
}


// Per containers.dev features spec, option values are primitives
// (string | boolean | number); the outer map is feature-ref -> options.
type FeatureOptions = Record<string, string | number | boolean>
type FeatureMap = Record<string, FeatureOptions>

// ---- Container-privilege escape hatches (#1380) ---------------------------
//
// The devcontainer_config JSON also carries the highest-blast-radius runtime
// knobs: privileged, capAdd, extra mounts, the docker --init reaper, extra
// containerEnv and the start hook (postStartCommand). These used to be
// editable only as a raw JSON blob; the structured controls in
// runtime-security-config.tsx read/write the exact same top-level keys the
// backend already understands (see internal/devcontainer + internal/provider
// CrewConfig). Field names match the provider's Docker HostConfig mapping.

/** One extra bind/volume mount. `readonly` maps to a read-only mount. */
export interface MountEntry {
  source: string
  target: string
  /** "bind" (default) or "volume". */
  type?: string
  readonly?: boolean
}

/** Everything the structured controls plus the raw escape hatch need to
 *  reconstruct a devcontainer_config losslessly. */
export interface ParsedDevcontainer {
  image: string
  features: FeatureMap
  containerEnv: Record<string, string>
  privileged: boolean
  init: boolean
  capAdd: string[]
  mounts: MountEntry[]
  /** postStartCommand flattened to newline-joined text for the editor. */
  postStartCommand: string
  /** Top-level keys the structured UI does not model, preserved verbatim so
   *  round-tripping never drops an operator's advanced config. */
  passthrough: Record<string, unknown>
}

/** Extra fields buildDevcontainerJSON serializes alongside image + features. */
export interface DevcontainerExtras {
  containerEnv?: Record<string, string>
  privileged?: boolean
  init?: boolean
  capAdd?: string[]
  mounts?: MountEntry[]
  postStartCommand?: string
  passthrough?: Record<string, unknown>
}

// Keys the structured UI models — everything else is passthrough.
const MODELED_KEYS = new Set([
  "image",
  "features",
  "containerEnv",
  "privileged",
  "init",
  "capAdd",
  "mounts",
  "postStartCommand",
])

// Curated set of Linux capabilities surfaced in the capAdd control. Names are
// the kernel names WITHOUT the CAP_ prefix (how Docker's CapAdd expects them).
// NET_BIND_SERVICE is the only cap Crewship auto-allows for community features
// (internal/devcontainer/features.go allowedFeatureCapAdd); the rest are
// operator-only escape hatches, and the widest-blast-radius ones are flagged.
export const KNOWN_CAPS: ReadonlyArray<{
  name: string
  description: string
  danger?: boolean
}> = [
  { name: "NET_BIND_SERVICE", description: "Bind to ports below 1024" },
  { name: "NET_RAW", description: "Raw/packet sockets (ping, DNS tunneling risk)", danger: true },
  { name: "NET_ADMIN", description: "Configure networking, interfaces, firewall", danger: true },
  { name: "SYS_ADMIN", description: "Broad admin ops — near-root, mount/namespaces", danger: true },
  { name: "SYS_PTRACE", description: "Trace/inspect other processes", danger: true },
  { name: "SYS_TIME", description: "Set the system clock" },
  { name: "SYS_NICE", description: "Change process priority / scheduling" },
  { name: "DAC_OVERRIDE", description: "Bypass file read/write/exec permission checks", danger: true },
  { name: "CHOWN", description: "Change file ownership" },
  { name: "FOWNER", description: "Bypass permission checks on owned files" },
  { name: "SETUID", description: "Change process UID", danger: true },
  { name: "SETGID", description: "Change process GID", danger: true },
  { name: "MKNOD", description: "Create device nodes" },
  { name: "AUDIT_WRITE", description: "Write to the kernel audit log" },
]

const KNOWN_CAP_NAMES = new Set(KNOWN_CAPS.map((c) => c.name))

// Capabilities the SAVE PATH will actually accept. Mirrors
// internal/devcontainer/features.go `allowedFeatureCapAdd`, which
// Config.ValidateSecurity enforces on crew create/update — anything outside it
// is a 400 (`ErrCapabilityNotAllowed`), not a silent drop.
//
// KNOWN_CAPS above is the descriptive catalog (what each cap means, how much
// blast radius it carries); this is the narrower "you may grant it directly"
// set. They are deliberately separate: the catalog still has to explain
// SYS_ADMIN so an operator understands the cap they're reading in a legacy
// stored config, but the UI must not offer it as a fresh pick that the server
// is guaranteed to refuse.
const SERVER_GRANTABLE_CAPS = new Set(["NET_BIND_SERVICE"])

/** True when the (normalized) capability is one the crew save path accepts
 *  directly. Broader capabilities require privileged mode instead. */
export function isServerGrantableCap(raw: string): boolean {
  return SERVER_GRANTABLE_CAPS.has(normalizeCap(raw))
}

/** Uppercases and strips a leading CAP_ so "cap_net_bind_service" and
 *  "NET_BIND_SERVICE" normalize to the same Docker cap name. */
export function normalizeCap(raw: string): string {
  const up = raw.trim().toUpperCase()
  return up.startsWith("CAP_") ? up.slice(4) : up
}

/** True when the (normalized) capability is one Crewship recognizes. */
export function isKnownCap(raw: string): boolean {
  return KNOWN_CAP_NAMES.has(normalizeCap(raw))
}

// Mount rules — mirror internal/devcontainer/mount_validate.go so the UI
// rejects a docker.sock / host-path bind or a volume the crew does not own
// before save instead of after.
const ALLOWED_MOUNT_SOURCES = new Set(["/dev/fuse"])
const VOLUME_NAME_RE = /^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/
const MAX_VOLUME_NAME_LEN = 255
/** A named volume must end with this variable; the runtime expands it to an
 *  id derived from the crew, so the volume is always the crew's own. */
export const CREW_VOLUME_TOKEN = "${devcontainerId}"
const DEVCONTAINER_ID_LEN = 16
const PROTECTED_MOUNT_TARGETS = [
  "/bin", "/boot", "/crew", "/dev", "/etc", "/home/agent", "/lib", "/lib32",
  "/lib64", "/libx32", "/opt/crew-tools", "/opt/crewship", "/opt/mise",
  "/output", "/proc", "/root", "/run", "/sbin", "/secrets", "/sys", "/tmp",
  "/usr", "/var/run", "/workspace",
]

/** True if `source` is a safe mount source: the /dev/fuse allowlist or a crew
 *  volume named `<name>-${devcontainerId}`. Host paths (leading "/") other
 *  than the allowlist are rejected — a container-escape primitive — and so is
 *  a bare volume name, which would attach any host volume of that name. */
export function isAllowedMountSource(source: string): boolean {
  if (!source) return false
  if (ALLOWED_MOUNT_SOURCES.has(source)) return true
  if (source[0] === "/") return false
  if (!source.endsWith(CREW_VOLUME_TOKEN)) return false
  const expanded = source.slice(0, -CREW_VOLUME_TOKEN.length) + "0".repeat(DEVCONTAINER_ID_LEN)
  if (expanded.length > MAX_VOLUME_NAME_LEN) return false
  if (expanded.toLowerCase().startsWith("crewship-")) return false
  return VOLUME_NAME_RE.test(expanded)
}

/** The mount type a source implies, mirroring devcontainer.MountTypeFor: a
 *  path is a bind, anything else a named volume. */
export function mountTypeFor(source: string): "bind" | "volume" {
  return source.trim().startsWith("/") ? "bind" : "volume"
}

/** True if `target` is a clean absolute path that does not cover, shadow or
 *  sit inside a path the runtime manages (/dev/fuse keeps its own path). */
export function isAllowedMountTarget(source: string, target: string): boolean {
  if (ALLOWED_MOUNT_SOURCES.has(source) && target === source) return true
  if (!target.startsWith("/") || target === "/" || target.endsWith("/")) return false
  if (target.split("/").some((seg, i) => i > 0 && (seg === "" || seg === "." || seg === ".."))) return false
  return !PROTECTED_MOUNT_TARGETS.some(
    (p) => target === p || target.startsWith(p + "/") || p.startsWith(target + "/"),
  )
}

// Flatten a devcontainer postStartCommand (string | string[] | map) to text.
function flattenCommand(raw: unknown): string {
  if (raw == null) return ""
  if (typeof raw === "string") return raw
  if (Array.isArray(raw)) return raw.filter((x) => typeof x === "string").join("\n")
  if (typeof raw === "object") {
    return Object.keys(raw as Record<string, unknown>)
      .sort()
      .map((k) => (raw as Record<string, unknown>)[k])
      .filter((v) => typeof v === "string")
      .join("\n")
  }
  return ""
}

function normalizeMounts(raw: unknown): MountEntry[] {
  if (!Array.isArray(raw)) return []
  const out: MountEntry[] = []
  for (const m of raw) {
    if (!m || typeof m !== "object") continue
    const src = (m as Record<string, unknown>).source
    const tgt = (m as Record<string, unknown>).target
    if (typeof src !== "string" || typeof tgt !== "string") continue
    const type = (m as Record<string, unknown>).type
    out.push({
      source: src,
      target: tgt,
      type: typeof type === "string" ? type : mountTypeFor(src),
      readonly: Boolean((m as Record<string, unknown>).readonly),
    })
  }
  return out
}

/** Full lossless parse of a devcontainer_config JSON string. */
export function parseDevcontainerFull(jsonStr: string): ParsedDevcontainer {
  const empty: ParsedDevcontainer = {
    image: DEFAULT_BASE_IMAGE,
    features: {},
    containerEnv: {},
    privileged: false,
    init: false,
    capAdd: [],
    mounts: [],
    postStartCommand: "",
    passthrough: {},
  }
  if (!jsonStr) return empty
  let parsed: Record<string, unknown>
  try {
    parsed = JSON.parse(jsonStr)
  } catch {
    return empty
  }
  if (!parsed || typeof parsed !== "object") return empty

  const passthrough: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(parsed)) {
    if (!MODELED_KEYS.has(k)) passthrough[k] = v
  }

  const capAddRaw = parsed.capAdd
  return {
    image: (typeof parsed.image === "string" && parsed.image) || DEFAULT_BASE_IMAGE,
    features: (parsed.features as FeatureMap) || {},
    containerEnv: (parsed.containerEnv as Record<string, string>) || {},
    privileged: Boolean(parsed.privileged),
    init: Boolean(parsed.init),
    capAdd: Array.isArray(capAddRaw) ? capAddRaw.filter((c) => typeof c === "string") : [],
    mounts: normalizeMounts(parsed.mounts),
    postStartCommand: flattenCommand(parsed.postStartCommand),
    passthrough,
  }
}

function parseDevcontainerConfig(jsonStr: string): {
  image: string
  features: FeatureMap
} {
  const full = parseDevcontainerFull(jsonStr)
  return { image: full.image, features: full.features }
}

// The visual editor models only a JSON object with string tool selectors.
// Preserve every other existing format rather than silently replacing it.
function visualMiseDocument(value: string): Record<string, unknown> | null {
  if (!value.trim()) return {}
  try {
    const parsed: unknown = JSON.parse(value)
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null
    const document = parsed as Record<string, unknown>
    if (document.tools !== undefined) {
      if (!document.tools || typeof document.tools !== "object" || Array.isArray(document.tools)) return null
      if (Object.values(document.tools).some(version => typeof version !== "string")) return null
    }
    return document
  } catch {
    return null
  }
}

function isVisualMiseConfig(value: string): boolean {
  return visualMiseDocument(value) !== null
}

function parseMiseConfig(value: string): Record<string, string> {
  return (visualMiseDocument(value)?.tools ?? {}) as Record<string, string>
}


function buildDevcontainerJSON(
  image: string,
  features: FeatureMap,
  extra?: DevcontainerExtras
): string {
  const config: Record<string, unknown> = { image }
  if (Object.keys(features).length > 0) {
    config.features = features
  }

  if (extra) {
    if (extra.containerEnv && Object.keys(extra.containerEnv).length > 0) {
      config.containerEnv = extra.containerEnv
    }
    if (extra.privileged) config.privileged = true
    if (extra.init) config.init = true
    if (extra.capAdd && extra.capAdd.length > 0) {
      config.capAdd = extra.capAdd
    }
    if (extra.mounts && extra.mounts.length > 0) {
      config.mounts = extra.mounts.map((m) => {
        const out: Record<string, unknown> = {
          source: m.source.trim(),
          target: m.target,
          // Derived, never taken from the row: the server refuses a type
          // that contradicts the source.
          type: mountTypeFor(m.source),
        }
        if (m.readonly) out.readonly = true
        return out
      })
    }
    if (extra.postStartCommand && extra.postStartCommand.trim()) {
      config.postStartCommand = extra.postStartCommand
    }
    // Re-emit unmodeled keys last so the advanced escape hatch never loses an
    // operator's hand-written config. Modeled keys above take precedence.
    if (extra.passthrough) {
      for (const [k, v] of Object.entries(extra.passthrough)) {
        if (!(k in config)) config[k] = v
      }
    }
  }

  return JSON.stringify(config, null, 2)
}

function buildMiseJSON(tools: Record<string, string>, previous = ""): string {
  const document = visualMiseDocument(previous)
  if (document === null) return previous
  // Tool edits must not silently unlock the environment or erase its env.
  const extras = { ...document }
  delete extras.tools
  if (Object.keys(tools).length === 0 && Object.keys(extras).length === 0) return ""
  return JSON.stringify({ ...extras, tools }, null, 2)
}


// ---- Component ------------------------------------------------------------


export type { CategoryFilter, FeatureOptions, FeatureMap }
export {
  CATEGORY_LABELS,
  CATEGORY_FILTERS,
  BASE_IMAGES,
  parseDevcontainerConfig,
  parseMiseConfig,
  isVisualMiseConfig,
  buildDevcontainerJSON,
  buildMiseJSON,
}
// DEFAULT_BASE_IMAGE and isCustomBaseImage are exported inline above.
// parseDevcontainerFull, buildDevcontainerJSON extras, MountEntry,
// ParsedDevcontainer, DevcontainerExtras, KNOWN_CAPS, normalizeCap, isKnownCap
// and isAllowedMountSource are exported inline at their declarations above.
