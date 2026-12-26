import type { QueryFunctionContext } from "@tanstack/react-query"

/** React Query keeps the data next to an error, which is right after an outage.
 *  A refusal (401, 403, 404) also drops what the query had read before. */
export function dropRefused(res: Pick<Response, "status">, { client, queryKey, signal }: Pick<QueryFunctionContext, "client" | "queryKey" | "signal">): void {
  if (signal.aborted || (res.status !== 401 && res.status !== 403 && res.status !== 404)) return
  client.getQueryCache().find({ queryKey, exact: true })?.setState({ data: undefined, dataUpdatedAt: 0, status: "pending" })
}
