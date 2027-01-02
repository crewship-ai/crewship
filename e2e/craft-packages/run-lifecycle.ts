// The gate controls a model-free turn. Match the host chat tracker's heartbeat
// interval and join any pending update before reporting the turn's exit.
export function trackGateRun(
  phase: (name: "request" | "started" | "heartbeat") => Promise<void>,
  terminate: (exit: 0 | 1) => Promise<void>,
) {
  let timer: ReturnType<typeof setInterval> | undefined
  let pending: Promise<void> | undefined
  let heartbeatError: Error | undefined
  let closing: Promise<void> | undefined

  async function start() {
    await phase("request")
    await phase("started")
    timer = setInterval(() => {
      if (pending || closing) return
      pending = phase("heartbeat")
        .catch((error: Error) => { heartbeatError ??= error })
        .finally(() => { pending = undefined })
    }, 10_000)
  }

  async function close(failed: boolean) {
    clearInterval(timer)
    await pending
    await terminate(failed || heartbeatError ? 1 : 0)
    if (heartbeatError) throw heartbeatError
  }

  return {
    start,
    finish: () => closing ??= close(false),
    fail: () => closing ??= close(true),
  }
}
