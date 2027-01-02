"use client"

import { useEffect, useState } from "react"
import { Star } from "lucide-react"
import { cn } from "@/lib/utils"

/** Browser preference only; IDs never grant access or cache conversation content. */
export function useChatFavorites(scope: string, previousScope?: string) {
  const key = `${scope}:favorites:v1`
  const [favorites, setFavorites] = useState<string[]>([])
  useEffect(() => {
    try {
      const current = localStorage.getItem(key)
      // Use classic favorites on the first V5 visit. An explicit V5 choice,
      // including an empty list, always wins on subsequent visits.
      const prior = current === null && previousScope ? localStorage.getItem(`${previousScope}:favorites:v1`) : null
      const saved: unknown = JSON.parse(current ?? prior ?? "[]")
      setFavorites(Array.isArray(saved) ? saved.filter((id): id is string => typeof id === "string") : [])
    } catch { setFavorites([]) }
  }, [key, previousScope])
  function toggle(id: string) {
    setFavorites((old) => {
      const next = old.includes(id) ? old.filter((value) => value !== id) : [...old, id]
      try { localStorage.setItem(key, JSON.stringify(next)) } catch { /* Works for this visit when storage is unavailable. */ }
      return next
    })
  }
  return { favorites, toggle }
}

export function FavoriteButton({ name, active, onClick }: { name: string; active: boolean; onClick: () => void }) {
  return <button type="button" aria-label={`${active ? "Unpin" : "Pin"} ${name}`} aria-pressed={active} title={`${active ? "Remove from" : "Add to"} Favorites`} onClick={onClick} className={cn("kit-tap flex size-7 coarse:size-[44px] shrink-0 items-center justify-center rounded-md text-muted-foreground hover:bg-accent", active && "text-gold")}><Star aria-hidden className={cn("size-3", active && "fill-current")} /></button>
}
