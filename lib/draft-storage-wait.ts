// A browser that refuses its storage and one that has not answered yet are different: only the
// second gets better by waiting. The stores mark an error whose deadline ran out.
const unanswered = new WeakSet<Error>()
export function noAnswer<E extends Error>(error: E): E { unanswered.add(error); return error }
export const storageDidNotAnswer = (error: unknown): boolean => error instanceof Error && unanswered.has(error)
