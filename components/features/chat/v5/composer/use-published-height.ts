import { useEffect, useRef } from "react"

/** Keeps an element's height in a CSS variable on <html> while it is on screen. */
export function usePublishedHeight(name: `--${string}`) {
  const ref = useRef<HTMLDivElement>(null)
  useEffect(() => {
    const el = ref.current
    if (!el || typeof ResizeObserver === "undefined") return
    const root = document.documentElement
    const publish = () => root.style.setProperty(name, `${el.offsetHeight}px`)
    publish()
    const observer = new ResizeObserver(publish)
    observer.observe(el)
    return () => { observer.disconnect(); root.style.removeProperty(name) }
  }, [name])
  return ref
}
