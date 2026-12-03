"use client"

import { useEffect, useState } from "react"

export type V5PanelLayout = "desktop" | "tablet" | "phone"

/** Phone below 768 px (the app's mobile breakpoint), tablet below 1100 px: there the panel lies over the thread (P11). */
export const V5_PHONE_BELOW = 768
export const V5_TABLET_BELOW = 1100

export function v5LayoutFor(width: number): V5PanelLayout {
  return width < V5_PHONE_BELOW ? "phone" : width < V5_TABLET_BELOW ? "tablet" : "desktop"
}

/** Only the layout follows the window; the panel's element tree does not, so an open editor survives a resize (P14). */
export function useV5PanelLayout(): V5PanelLayout {
  const [layout, setLayout] = useState<V5PanelLayout>(() => typeof window === "undefined" ? "desktop" : v5LayoutFor(window.innerWidth))
  useEffect(() => {
    const update = () => setLayout(v5LayoutFor(window.innerWidth))
    update()
    window.addEventListener("resize", update)
    return () => window.removeEventListener("resize", update)
  }, [])
  return layout
}
