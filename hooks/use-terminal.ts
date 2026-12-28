"use client"

import { resolveWsBase } from "@/lib/server-base"
import { useCallback, useEffect, useRef, useState } from "react"
import { Terminal } from "@xterm/xterm"
import { FitAddon } from "@xterm/addon-fit"
import { WebLinksAddon } from "@xterm/addon-web-links"
import { apiFetch } from "@/lib/api-fetch"

/** Connection status for the WebSocket-based terminal session. "denied": the
 *  server refused this person, so connecting again gives the same answer. */
export type TerminalStatus = "connecting" | "connected" | "disconnected" | "error" | "denied"

interface UseTerminalOptions {
  containerRef: React.RefObject<HTMLDivElement | null>
  crewId: string
  crewSlug: string
  mode?: "shell" | "attach"
  agentSlug?: string
  enabled?: boolean
  key?: number
}

interface UseTerminalResult {
  status: TerminalStatus
  disconnect: () => void
}

/**
 * Manages an xterm.js terminal instance connected to a crew container via WebSocket.
 * Supports shell and attach modes, auto-resize, and binary data streaming.
 */
export function useTerminal(options: UseTerminalOptions): UseTerminalResult {
  const { containerRef, crewId, crewSlug, mode = "shell", agentSlug, enabled = true, key = 0 } = options
  const [status, setStatus] = useState<TerminalStatus>("disconnected")
  const terminalRef = useRef<Terminal | null>(null)
  const wsRef = useRef<WebSocket | null>(null)
  const fitAddonRef = useRef<FitAddon | null>(null)
  const observerRef = useRef<ResizeObserver | null>(null)
  const connectionGenerationRef = useRef(0)

  const disconnect = useCallback(() => {
    // Invalidate pending token requests and queued callbacks before teardown.
    connectionGenerationRef.current += 1
    observerRef.current?.disconnect()
    observerRef.current = null
    if (wsRef.current) {
      wsRef.current.close()
      wsRef.current = null
    }
    if (terminalRef.current) {
      terminalRef.current.dispose()
      terminalRef.current = null
    }
    fitAddonRef.current = null
    setStatus("disconnected")
  }, [])

  useEffect(() => {
    if (!enabled || !containerRef.current) return

    let cancelled = false
    const generation = connectionGenerationRef.current
    const isCancelled = () => cancelled || connectionGenerationRef.current !== generation
    const el = containerRef.current

    async function connect() {
      try {
        setStatus("connecting")

        // Fetch WS token.
        const tokenRes = await apiFetch("/api/v1/ws-token")
        if (isCancelled()) return
        if (!tokenRes.ok) {
          setStatus("error")
          return
        }
        const { token } = await tokenRes.json()
        if (isCancelled()) return
        if (typeof token !== "string" || token.length === 0) {
          setStatus("error")
          return
        }

        // Build WebSocket URL via the server-base seam; the dev-port
        // remap below only applies to the same-origin default (the shell
        // base already points at the backend directly).
        let wsBase = resolveWsBase()
        if (wsBase === `ws://${window.location.host}` || wsBase === `wss://${window.location.host}`) {
          // Dev mode: Next.js on :3001/:3011, backend on :8080/:8081
          const devPort = parseInt(window.location.port, 10)
          if (devPort >= 3001 && devPort <= 3019) {
            const backendPort = 8080 + (devPort - 3001)
            const proto = window.location.protocol === "https:" ? "wss:" : "ws:"
            wsBase = `${proto}//${window.location.hostname}:${backendPort}`
          }
        }
        const wsUrl = `${wsBase}/ws/terminal`

        // Create terminal.
        const terminal = new Terminal({
          cursorBlink: true,
          fontSize: 13,
          fontFamily: "'JetBrains Mono', 'Fira Code', 'Cascadia Code', Menlo, monospace",
          theme: {
            background: "#0a0a0a",
            foreground: "#e5e5e5",
            cursor: "#e5e5e5",
            selectionBackground: "#3b3b3b",
          },
          allowProposedApi: true,
        })

        const fitAddon = new FitAddon()
        terminal.loadAddon(fitAddon)
        terminal.loadAddon(new WebLinksAddon())
        terminal.open(el)
        fitAddon.fit()

        terminalRef.current = terminal
        fitAddonRef.current = fitAddon

        // Open WebSocket (without token in URL — authenticate after open).
        const ws = new WebSocket(wsUrl)
        let denied = false
        ws.binaryType = "arraybuffer"
        wsRef.current = ws

        ws.onopen = () => {
          if (isCancelled()) { ws.close(); return }
          // Authenticate first, then send init message.
          ws.send(JSON.stringify({ type: "auth", token }))
          const initMsg = JSON.stringify({
            mode,
            crew_id: crewId,
            crew_slug: crewSlug,
            agent_slug: agentSlug || "",
            rows: terminal.rows,
            cols: terminal.cols,
          })
          ws.send(initMsg)
          setStatus("connected")
        }

        ws.onmessage = (event) => {
          if (isCancelled()) return
          if (event.data instanceof ArrayBuffer) {
            // Binary: raw terminal output.
            terminal.write(new Uint8Array(event.data))
          } else if (typeof event.data === "string") {
            // Text: JSON control message (e.g., error).
            try {
              const msg = JSON.parse(event.data)
              if (msg.type === "error") {
                denied = msg.code === "access_denied"
                terminal.writeln(`\r\n\x1b[31mError: ${msg.message}\x1b[0m`)
                setStatus(denied ? "denied" : "error")
              } else if (msg.type === "info") {
                terminal.writeln(`\r\n\x1b[33m${msg.message}\x1b[0m`)
              }
            } catch {
              // Not JSON, write as text.
              terminal.write(event.data)
            }
          }
        }

        ws.onclose = () => {
          if (!isCancelled() && !denied) {
            terminal.writeln("\r\n\x1b[90m[Connection closed]\x1b[0m")
            setStatus("disconnected")
          }
        }

        ws.onerror = () => {
          if (!isCancelled() && !denied) setStatus("error")
        }

        // Terminal input → WebSocket.
        terminal.onData((data) => {
          if (!isCancelled() && ws.readyState === WebSocket.OPEN) {
            const encoder = new TextEncoder()
            ws.send(encoder.encode(data))
          }
        })

        // Terminal resize → WebSocket.
        terminal.onResize(({ rows, cols }) => {
          if (!isCancelled() && ws.readyState === WebSocket.OPEN) {
            ws.send(JSON.stringify({ type: "resize", rows, cols }))
          }
        })

        // Auto-fit on container resize.
        const observer = new ResizeObserver(() => {
          if (!isCancelled() && fitAddonRef.current) {
            fitAddonRef.current.fit()
          }
        })
        observer.observe(el)
        observerRef.current = observer
      } catch {
        if (!isCancelled()) setStatus("error")
      }
    }

    connect()

    return () => {
      cancelled = true
      disconnect()
    }
  }, [enabled, crewId, crewSlug, mode, agentSlug, key, containerRef, disconnect])

  return { status, disconnect }
}
