import { useEffect, useState } from "react"
import { createRoot } from "react-dom/client"
import { toast as sonner } from "sonner"
import { UnconfirmedNote } from "@/components/features/chat/unconfirmed-note"
import { ChatComposer } from "@/components/features/chat/composer/chat-composer"
import { V5NewChatPage, type V5NewChatAgent } from "@/components/features/chat/v5/new-chat/v5-new-chat-page"
import { useChat } from "@/hooks/use-chat"
import { apiFetch } from "@/lib/api-fetch"
import { CHAT_V5_SEND_OPT_INS } from "@/lib/chat-v5-api"
import { Toaster } from "@/components/ui/sonner"

const params = new URLSearchParams(location.search)
// Only the two existing scenario chats can be selected by the URL.
// New chat IDs come from the fixture server after the first message.
const fixtureChat = ["c1", "c2"].find(chat => chat === params.get("chat"))
void sonner

/** The product's composer and chat hook, joined the way ChatPanel joins them. */
function Chat({ id, restricted }: { id: string; restricted: boolean }) {
  const [refusal, setRefusal] = useState<{ id: number; code: string; message?: string } | null>(null)
  const chat = useChat({
    sendOptIns: CHAT_V5_SEND_OPT_INS, executionProfile: restricted ? "restricted" : "trusted", workspaceId: "ws-fixture", currentUserId: "fixture-human", sessionId: id,
    wsUrl: `ws://${location.host}/ws`, getToken: async () => "fixture",
    onSendRefused: (code, message) => setRefusal((old) => ({ id: (old?.id ?? 0) + 1, code, message })),
  })
  const { loadHistory } = chat
  useEffect(() => {
    let left = false
    const read = async (): Promise<void> => {
      const res = await apiFetch(`/api/v1/chats/${id}/messages?workspace_id=ws-fixture`).catch(() => null)
      if (left) return
      if (!res?.ok) { setTimeout(() => void read(), 500); return }
      const { messages } = await res.json() as { messages: { id: string; role: "user" | "assistant"; content: string; ts: string; author_user_id?: string }[] }
      loadHistory(messages.map((m) => ({ ...m, timestamp: new Date(m.ts) })))
    }
    void read()
    return () => { left = true }
  }, [id, loadHistory])
  return <main>
    <p data-testid="connection">{chat.connectionStatus}</p>
    <ol>{chat.turns.map((t) => <li key={t.id} data-role={t.role}>{t.parts.map((p) => p.content).join("")}{t.unconfirmed && <UnconfirmedNote onTakeBack={() => chat.takeBackUnconfirmed(t.id)} />}</li>)}</ol>
    <ChatComposer agentId="agent-1" sessionId={id} agentName="Riley" variant="desktop" isStreaming={chat.isStreaming} queueWhileStreaming connectionStatus={chat.connectionStatus} stopGeneration={chat.stopGeneration} ensureSession={async () => true} sendMessage={chat.sendOrQueue} sendRefusal={refusal} />
  </main>
}

function App() {
  const [opened, setOpened] = useState<string | null>(null)
  const [room, setRoom] = useState<string | null>(null)
  const id = opened ?? fixtureChat
  if (location.pathname === "/login") return <h1>Sign in</h1>
  if (id) return <Chat id={id} restricted={params.has("restricted")} />
  if (room) return <p data-testid="room">{room}</p>
  return <V5NewChatPage workspaceId="ws-fixture" agents={[{ id: "agent-1", name: "Riley", slug: "riley", status: "IDLE" } as V5NewChatAgent]} people={[]} userName="Fixture" currentUserId="fixture-human" onStarted={(r) => setOpened(r.chatId)} onOpenRoom={setRoom} />
}

// The app shell sends a person whose sign-in ended to the login page.
addEventListener("auth:session-expired", () => { location.href = "/login" })
createRoot(document.getElementById("root")!).render(<><App /><Toaster /></>)
