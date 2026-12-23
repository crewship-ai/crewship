import type { AppLanguage } from "@/lib/pages/app-kit/language"

/* What the page says around the App. Before the App is open its language is not known, so the browser's is used. */
const en = {
  loading: "Loading…",
  invited: "An App has been shared with you.",
  noAccount: "You don't need an account.",
  open: "Open", opening: "Opening…",
  code: "Access code", enterCode: "Enter the access code you were given.", wrongCode: "This access code is not right.",
  wait: "Too many tries. Wait a moment and try again.",
  https: "This link works only over HTTPS. Ask the person who sent it for the right address.",
  offline: "The page could not be loaded. Check your connection.",
  failed: "Something went wrong on the server. Try again in a moment.",
  again: "Try again",
  gone: "This link is not available.",
  reopen: "Open the link you were sent again.",
  needNew: "You can ask for a new link.",
  email: "Your e-mail address", newLink: "Email me a new link", asking: "Sending…",
  asked: "If this address was invited, a new link is on its way.",
  badEmail: "Enter your e-mail address.",
  noMail: "Ask the person who sent you the link for a new one.",
  until: (name: string, date: string) => `${name} · Link works until ${date}`,
  signOut: "Sign out on this device",
  signedOut: "You are signed out on this device.", signedOutHow: "To come back, open the link you were sent again.",
  notSignedOut: "You are still signed in. Check your connection and try again.",
  notSaved: "Something you wrote is not saved or sent yet. Sign out again to leave without it.",
  kept: "You wrote this and did not send it. Copy it if you need it.", keptName: "What was not sent",
  left: "The form changed, and these answers have no place in it any more. Copy them if you need them.",
  lost: "No connection. You may not see the latest version.",
  noApp: "This App cannot be shown. Tell the person who sent you the link.",
  messages: {
    title: "Messages", fresh: (count: number) => `Messages · ${count} new`, close: "Close messages", you: "You", none: "No messages yet.",
    unread: "The messages could not be loaded. Check your connection.", write: "Write a message", send: "Send", sending: "Sending…",
    readers: "Only you and the project team can read these messages.",
    failed: {
      offline: "Not sent. Check your connection and send it again.", failed: "Not sent. Something went wrong on the server. Try again in a moment.", wait: "Not sent. You sent many messages at once. Try again later.",
      full: "Not sent. There is no room for more of your messages here. Contact the person who sent you the link another way.", long: "Not sent. A message can have at most 2,000 characters.",
    },
  },
}

export type ClientWords = typeof en

const cs: ClientWords = {
  loading: "Načítá se…",
  invited: "Někdo s vámi sdílí App.",
  noAccount: "Účet nepotřebujete.",
  open: "Otevřít", opening: "Otevírá se…",
  code: "Přístupový kód", enterCode: "Zadejte přístupový kód, který jste dostali.", wrongCode: "Tento přístupový kód není správný.",
  wait: "Příliš mnoho pokusů. Chvíli počkejte a zkuste to znovu.",
  https: "Tento odkaz funguje jen přes HTTPS. Požádejte odesílatele o správnou adresu.",
  offline: "Stránku se nepodařilo načíst. Zkontrolujte připojení.",
  failed: "Na serveru se něco nepovedlo. Zkuste to za chvíli znovu.",
  again: "Zkusit znovu",
  gone: "Tento odkaz není dostupný.",
  reopen: "Otevřete znovu odkaz, který jste dostali.",
  needNew: "Můžete si nechat poslat nový.",
  email: "Váš e-mail", newLink: "Poslat nový odkaz", asking: "Odesílá se…",
  asked: "Pokud byla tato adresa pozvaná, nový odkaz je na cestě.",
  badEmail: "Zadejte svůj e-mail.",
  noMail: "O nový odkaz požádejte toho, kdo vám ho poslal.",
  until: (name, date) => `${name} · Odkaz platí do ${date}`,
  signOut: "Odhlásit na tomto zařízení",
  signedOut: "Na tomto zařízení jste odhlášeni.", signedOutHow: "Vrátíte se přes odkaz, který jste dostali.",
  notSignedOut: "Stále jste přihlášeni. Zkontrolujte připojení a zkuste to znovu.",
  notSaved: "Něco z toho, co jste napsali, ještě není uložené nebo odeslané. Odhlaste se znovu, pokud chcete odejít bez toho.",
  kept: "Toto jste napsali a neodeslali. Pokud to potřebujete, zkopírujte si to.", keptName: "Co se neodeslalo",
  left: "Formulář se změnil a tyto odpovědi v něm už nemají místo. Pokud je potřebujete, zkopírujte si je.",
  lost: "Bez připojení. Možná nevidíte nejnovější verzi.",
  noApp: "Tuto App nejde zobrazit. Dejte vědět tomu, kdo vám odkaz poslal.",
  messages: {
    title: "Zprávy", fresh: count => `Zprávy · nové: ${count}`, close: "Zavřít zprávy", you: "Vy", none: "Zatím žádné zprávy.",
    unread: "Zprávy se nepodařilo načíst. Zkontrolujte připojení.", write: "Napište zprávu", send: "Odeslat", sending: "Odesílá se…",
    readers: "Zprávy uvidíte jen vy a lidé z projektu.",
    failed: {
      offline: "Neodesláno. Zkontrolujte připojení a odešlete ji znovu.", failed: "Neodesláno. Na serveru se něco nepovedlo. Zkuste to za chvíli znovu.", wait: "Neodesláno. Poslali jste moc zpráv najednou. Zkuste to později.",
      full: "Neodesláno. Na další vaše zprávy tu už není místo. Spojte se s tím, kdo vám odkaz poslal, jinak.", long: "Neodesláno. Zpráva může mít nejvýš 2 000 znaků.",
    },
  },
}

export const CLIENT_WORDS: Record<AppLanguage, ClientWords> = { en, cs }

export function browserLanguage(): AppLanguage {
  for (const language of navigator.languages ?? []) {
    const short = language.slice(0, 2).toLowerCase()
    if (Object.hasOwn(CLIENT_WORDS, short)) return short as AppLanguage
  }
  return "en"
}
