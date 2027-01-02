import { useEffect, useId, useRef, useState, useSyncExternalStore, type FormEvent } from "react"
import { X } from "lucide-react"
import { Dialog } from "radix-ui"
import { useBackGesture } from "@/components/features/app-kit/back-gesture"
import type { AppLanguage } from "@/lib/pages/app-kit/language"
import type { ClientThread } from "./thread"
import { CLIENT_WORDS } from "./words"

/** The button and the window with the messages: beside the App on a computer, over it on a phone. */
export function Messages({ thread, lang }: { thread: ClientThread; lang: AppLanguage }) {
  const [open, setOpen] = useState(false)
  const view = useSyncExternalStore(thread.subscribe, thread.read)
  const { messages: words } = CLIENT_WORDS[lang]
  const change = (next: boolean) => { setOpen(next); thread.look(next) }
  useEffect(() => () => thread.look(false), [thread])
  return <Dialog.Root open={open} onOpenChange={change}>
    <Dialog.Trigger className="client-quiet">{view.unseen ? words.fresh(view.unseen) : words.title}</Dialog.Trigger>
    <Dialog.Portal><Dialog.Content className="client-messages" lang={lang} aria-describedby={undefined}><Thread thread={thread} lang={lang} onClose={() => change(false)} /></Dialog.Content></Dialog.Portal>
  </Dialog.Root>
}

function Thread({ thread, lang, onClose }: { thread: ClientThread; lang: AppLanguage; onClose: () => void }) {
  const { messages, text, busy, said } = useSyncExternalStore(thread.subscribe, thread.read)
  const { messages: words, again, loading } = CLIENT_WORDS[lang]
  const field = useId()
  const list = useRef<HTMLDivElement>(null)
  useBackGesture(onClose)
  const last = messages?.at(-1)?.id
  useEffect(() => { if (list.current) list.current.scrollTop = list.current.scrollHeight }, [last])
  const when = new Intl.DateTimeFormat(lang, { dateStyle: "medium", timeStyle: "short" })
  const send = (event: FormEvent) => { event.preventDefault(); void thread.send() }
  return <>
    <div className="client-messages-head">
      <Dialog.Title>{words.title}</Dialog.Title>
      <Dialog.Close aria-label={words.close}><X aria-hidden /></Dialog.Close>
    </div>
    <div ref={list} className="client-messages-list" role="log" aria-label={words.title} tabIndex={0}>
      {messages?.map(message => <article key={message.id} data-mine={message.author_kind === "client" ? "" : undefined}>
        <p className="client-messages-by">{message.author_kind === "client" ? words.you : message.author_name} · <time dateTime={message.created_at}>{when.format(new Date(message.created_at))}</time></p>
        <p className="client-messages-text">{message.body}</p>
      </article>)}
      {messages?.length === 0 && <p>{words.none}</p>}
      {!messages && said !== "unread" && <p role="status">{loading}</p>}
      {!messages && said === "unread" && <><p role="alert">{words.unread}</p><button type="button" onClick={() => void thread.refresh()}>{again}</button></>}
    </div>
    <form onSubmit={send}>
      <label htmlFor={field}>{words.write}</label>
      <textarea id={field} rows={3} value={text} aria-describedby={`${field}_says`} onChange={event => thread.write(event.target.value)} />
      <p role="alert" id={`${field}_says`}>{said && said !== "unread" ? words.failed[said] : ""}</p>
      <button type="submit" aria-disabled={busy || !text.trim()}>{busy ? words.sending : words.send}</button>
      <p className="client-messages-by">{words.readers}</p>
    </form>
  </>
}
