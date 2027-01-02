"use client"

import { MCPLogo } from "@/components/icons/mcp-logos"
import { brandColor, getBrand } from "@/lib/credential-providers/registry"

// The palette's two marks that need the brand registries (every brand's SVG,
// about 200 KiB gzipped). The palette is on every page, so it loads this file
// only when it has a credential or an integration to draw.

/**
 * A credential's provider mark, from the same registry /credentials draws
 * from. Falls back to the registry's generic entry, so an unknown provider
 * still gets a glyph rather than a hole.
 */
export function CredentialBrand({ provider }: { provider: string }) {
  const brand = getBrand(provider)
  const Icon = brand.Icon
  return (
    <span data-credential-brand={provider} className="flex h-4 w-4 shrink-0 items-center justify-center">
      <Icon className="h-4 w-4" style={{ color: brandColor(brand) }} aria-label={brand.label} />
    </span>
  )
}

export function IntegrationBrand({ name, transport }: { name: string; transport: string }) {
  return <MCPLogo name={name} transport={transport} className="h-4 w-4 shrink-0" />
}
