/** Runs whose reply this page watched being written. A reply read back from history is not one of them. */
const live = new Set<string>()

export function noteLiveRun(runId: string): void { live.add(runId) }

/** True once per watched run: its first file opens beside the chat by itself, later ones only when asked for. */
export function takeLiveRun(runId: string): boolean { return live.delete(runId) }
