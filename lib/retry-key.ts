import { randomUUIDv4 } from "@/lib/random-id"

/**
 * The Idempotency-Key of one thing a person asked for. Trying the same thing
 * again after an answer was lost carries the same key, so the server returns
 * what the first try made; something changed is a new request. Call `done`
 * once it succeeded: saying the same thing twice on purpose is allowed.
 */
export class RetryKey {
  private asked: { what: string; key: string } | null = null

  for(...what: unknown[]): string {
    const text = JSON.stringify(what)
    if (this.asked?.what !== text) this.asked = { what: text, key: randomUUIDv4() }
    return this.asked!.key
  }

  done(): void { this.asked = null }
}
