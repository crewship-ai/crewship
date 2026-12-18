"use client"

/**
 * What the Vault's Secrets list shares: its page size, the secret row's shape
 * and the service mark on a neutral tile. The Harbor 2 table that lived here
 * became the quiet rows of secrets-quiet-list.tsx (Harbor 4).
 */

import { getBrand } from "@/lib/credential-providers/registry"
import type { CredentialLike } from "@/lib/credentials/facets"
import { cn } from "@/lib/utils"

export const VAULT_PAGE_SIZE = 50

export interface VaultSecret extends CredentialLike {
  name: string
  type: string
  security_level_label?: string | null
  /** PROTECTED / EXCEPTION / REFUSED (credentials PRD 1.0 §1); absent on an older server. */
  delivery_mode?: string | null
  delivery_reason?: string | null
}

/** The service mark on a neutral tile; the glyph says the service, in text colour (Harbor 4, rule 5). */
export function BrandTile({ provider, size = 28 }: { provider: string; size?: 28 | 40 | 52 }) {
  const brand = getBrand(provider)
  const Icon = brand.Icon
  return (
    <span
      aria-hidden
      className={cn(
        "inline-grid shrink-0 place-items-center rounded-lg border border-border bg-muted",
        size === 28 ? "size-7" : size === 40 ? "size-10" : "size-[52px] rounded-xl",
      )}
    >
      <Icon className={cn("text-muted-foreground", size === 28 ? "size-4" : size === 40 ? "size-5" : "size-7")} />
    </span>
  )
}
