"use client"

import * as React from "react"

/**
 * How a panel is drawn. `card` is Pages' own: a framed card with its state in
 * the corner. `page` is a Dashboard in the Artifacts frame, which reads as one
 * page: no frames, large numbers, and no word for a state the header already
 * says. Only the drawing differs; the data, actions and rules are the same.
 */
export type PanelLook = "card" | "page"

const PanelLookContext = React.createContext<PanelLook>("card")
export const PanelLookProvider = PanelLookContext.Provider
export const usePanelLook = () => React.useContext(PanelLookContext)
