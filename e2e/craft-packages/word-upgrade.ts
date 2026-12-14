// The gate shares one server. Activation must happen once even if opening the
// retained editor fails, or the next test would exercise the wrong package.
export async function activateWordDefault<T>(prepare: () => Promise<T>, activate: () => Promise<void>): Promise<T> {
  let retained: { ok: true; value: T } | { ok: false; error: unknown }
  try {
    retained = { ok: true, value: await prepare() }
  } catch (error) {
    retained = { ok: false, error }
  }
  try {
    await activate()
  } catch (error) {
    if (retained.ok) throw error
    // Keep the first failure and its stack. Installation errors can contain
    // request bodies, so report the second failure without its payload.
    console.error("WordCraft default activation also failed after retained editor setup failed.")
  }
  if (!retained.ok) throw retained.error
  return retained.value
}
