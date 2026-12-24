import { useEffect, useRef } from "react"

/**
 * A row of tabs that may be wider than a phone: the open one is moved into view,
 * and `data-more` says on which side the row goes on.
 */
export function useTabStrip(open: string) {
  const strip = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const row = strip.current
    if (!row) return
    const tell = () => {
      const before = row.scrollLeft > 1, after = row.scrollLeft + row.clientWidth < row.scrollWidth - 1
      row.dataset.more = before && after ? "both" : before ? "before" : after ? "after" : ""
    }
    const show = () => {
      const tab = row.querySelector<HTMLElement>(`[aria-current="page"], [aria-selected="true"]`)
      if (tab) row.scrollLeft = tab.offsetLeft - (row.clientWidth - tab.offsetWidth) / 2
      tell()
    }
    show()
    row.addEventListener("scroll", tell, { passive: true })
    // The width is not known while the App is hidden or its font is loading.
    const resized = typeof ResizeObserver === "undefined" ? undefined : new ResizeObserver(show)
    resized?.observe(row)
    return () => { row.removeEventListener("scroll", tell); resized?.disconnect() }
  }, [open])
  return strip
}
