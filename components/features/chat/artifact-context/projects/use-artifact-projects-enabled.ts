import { chatCraftLease } from "@/lib/feature-flags"

/** Build-time gate for the proposed Craft lease surface. */
export function useCraftLeaseEnabled(): boolean {
  return chatCraftLease()
}
