/** A failed transport can race a committed transfer. Only repeat the read. */
export async function transferProof<T extends { mine: boolean; generation: string | null }>(
  post: () => Promise<unknown>,
  read: () => Promise<T>,
  active: () => boolean,
  generation: string,
  fromReply?: (reply: unknown) => T | undefined,
): Promise<{ kind: "transferred" | "reacquired"; view: T }> {
  let reply: unknown, lost = false
  try { reply = await post() }
  catch (error) {
    if (!(error instanceof TypeError || error instanceof SyntaxError)) throw error
    lost = true
  }
  for (const delay of [0, 100, 200]) {
    if (delay) await new Promise(resolve => setTimeout(resolve, delay))
    if (!active()) throw Error("native_admission_retired")
    const parsed = !delay && !lost ? fromReply?.(reply) : undefined
    const proof = parsed ?? await read()
    if (!active()) throw Error("native_admission_retired")
    if (!proof.mine) return { kind: "transferred", view: proof }
    if (proof.generation && proof.generation !== generation) return { kind: "reacquired", view: proof }
  }
  throw Error("custody_transfer_unconfirmed")
}
