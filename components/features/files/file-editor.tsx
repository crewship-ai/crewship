"use client"

import { useRef, useEffect, useCallback } from "react"
import { EditorView, keymap, lineNumbers, highlightActiveLine, highlightActiveLineGutter } from "@codemirror/view"
import { Compartment, EditorState, type Extension } from "@codemirror/state"
import { defaultKeymap, indentWithTab, history, historyKeymap } from "@codemirror/commands"
import { bracketMatching, indentOnInput, syntaxHighlighting, defaultHighlightStyle } from "@codemirror/language"
import { oneDark } from "@codemirror/theme-one-dark"
import { python } from "@codemirror/lang-python"
import { javascript } from "@codemirror/lang-javascript"
import { json } from "@codemirror/lang-json"
import { yaml } from "@codemirror/lang-yaml"
import { html } from "@codemirror/lang-html"
import { css } from "@codemirror/lang-css"
import { markdown } from "@codemirror/lang-markdown"

function getLanguageExtension(lang: string) {
  switch (lang) {
    case "python": return python()
    case "javascript": case "jsx": return javascript({ jsx: true })
    case "typescript": case "tsx": return javascript({ jsx: true, typescript: true })
    case "json": return json()
    case "yaml": return yaml()
    case "html": case "xml": case "svg": return html()
    case "css": case "scss": case "less": return css()
    case "markdown": return markdown()
    default: return []
  }
}

interface FileEditorProps {
  /** The text the editor starts with. Another text starts it anew. */
  code: string
  /**
   * The saved text, when it moves on while the editor stays: a save confirms
   * the version it sent, and what was typed since then is still unsaved.
   */
  savedCode?: string
  language: string
  onSave: (content: string) => void
  onDirtyChange?: (dirty: boolean) => void
  saveRef?: React.MutableRefObject<(() => void) | null>
  /**
   * Fires with the 1-indexed line the caret sits on, whenever it moves.
   *
   * Lets a caller tie the caret to something outside the editor — the
   * routine split view uses it to select the graph node the edited
   * lines define. Fires often (every arrow key), so consumers should
   * dedupe on whatever they actually derive from the line.
   */
  onCursorLine?: (line: number) => void
  /**
   * Fires with the full document whenever it changes.
   *
   * For callers that derive something from the text itself — the
   * routine editor maps caret lines onto steps, and those spans move
   * the moment anyone types. Fires per keystroke; debounce or defer
   * downstream if the derivation is expensive.
   */
  onDocChange?: (text: string) => void
  /**
   * Extra CodeMirror extensions appended to the base set.
   *
   * Lets a caller add language-specific intelligence — the routine DSL
   * editor adds schema completion and inline diagnostics — without this
   * shared component learning about every format that uses it.
   *
   * Identity matters: the editor rebuilds when this changes, so pass a
   * memoized array or the buffer resets on every render.
   */
  extraExtensions?: Extension[]
  readOnly?: boolean
  autoFocus?: boolean
}

export function FileEditor({
  code,
  savedCode = code,
  language,
  onSave,
  onDirtyChange,
  saveRef,
  onCursorLine,
  onDocChange,
  extraExtensions,
  readOnly = false,
  autoFocus = true,
}: FileEditorProps) {
  const access = useRef(new Compartment())
  const containerRef = useRef<HTMLDivElement>(null)
  const viewRef = useRef<EditorView | null>(null)
  const onSaveRef = useRef(onSave)
  const onDirtyChangeRef = useRef(onDirtyChange)
  const onCursorLineRef = useRef(onCursorLine)
  const onDocChangeRef = useRef(onDocChange)
  const savedCodeRef = useRef(savedCode)

  onSaveRef.current = onSave
  onDirtyChangeRef.current = onDirtyChange
  onCursorLineRef.current = onCursorLine
  onDocChangeRef.current = onDocChange

  const handleSave = useCallback(() => {
    if (viewRef.current) {
      onSaveRef.current(viewRef.current.state.doc.toString())
    }
  }, [])

  useEffect(() => {
    if (saveRef) saveRef.current = handleSave
    return () => { if (saveRef) saveRef.current = null }
  }, [saveRef, handleSave])

  useEffect(() => {
    if (!containerRef.current) return

    const saveKeymap = keymap.of([{
      key: "Mod-s",
      run: () => { handleSave(); return true },
    }])

    const updateListener = EditorView.updateListener.of((update) => {
      if (update.docChanged) {
        const current = update.state.doc.toString()
        onDirtyChangeRef.current?.(current !== savedCodeRef.current)
        onDocChangeRef.current?.(current)
      }
      // selectionSet covers clicks and arrow keys; docChanged covers
      // typing, which moves the caret without setting the selection.
      if ((update.selectionSet || update.docChanged) && onCursorLineRef.current) {
        const head = update.state.selection.main.head
        onCursorLineRef.current(update.state.doc.lineAt(head).number)
      }
    })

    const state = EditorState.create({
      doc: code,
      extensions: [
        access.current.of([EditorState.readOnly.of(readOnly), EditorView.editable.of(!readOnly)]),
        lineNumbers(),
        highlightActiveLine(),
        highlightActiveLineGutter(),
        history(),
        bracketMatching(),
        indentOnInput(),
        syntaxHighlighting(defaultHighlightStyle, { fallback: true }),
        oneDark,
        getLanguageExtension(language),
        keymap.of([...defaultKeymap, ...historyKeymap, indentWithTab]),
        saveKeymap,
        updateListener,
        ...(extraExtensions ?? []),
        EditorView.theme({
          "&": { height: "100%", fontSize: "13px" },
          ".cm-scroller": { overflow: "auto", fontFamily: "var(--font-mono, monospace)" },
          ".cm-content": { padding: "8px 0" },
        }),
      ],
    })

    const view = new EditorView({ state, parent: containerRef.current })
    viewRef.current = view
    if (autoFocus) view.focus()

    return () => { view.destroy(); viewRef.current = null }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [code, language, extraExtensions, autoFocus])

  useEffect(() => {
    if (savedCodeRef.current === savedCode) return
    savedCodeRef.current = savedCode
    if (viewRef.current) onDirtyChangeRef.current?.(viewRef.current.state.doc.toString() !== savedCode)
  }, [savedCode])

  useEffect(() => {
    viewRef.current?.dispatch({ effects: access.current.reconfigure([EditorState.readOnly.of(readOnly), EditorView.editable.of(!readOnly)]) })
  }, [readOnly])

  return <div ref={containerRef} className="h-full w-full overflow-hidden" />
}
