import { StrictMode } from "react"
import { createRoot } from "react-dom/client"
import { ClientPage } from "./client-page"
import { takeLink } from "./link"
import "./client-page.css"

// Before anything else: the token must not stay in the address.
const link = takeLink()
createRoot(document.getElementById("client-page")!).render(<StrictMode><ClientPage link={link} /></StrictMode>)
