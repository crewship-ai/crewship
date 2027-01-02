/*
 * What the viewer of an attached file says. An App hands it these words in the
 * App's own language; everywhere else they are English.
 */
const en = {
  preview: (name: string) => `Preview ${name}`,
  loading: "Loading preview…",
  /** `reason` is the English sentence of the failed read. */
  notLoaded: (reason: string, tooLarge: boolean) => reason || (tooLarge ? "This file is too large for a preview. Download it to open it." : "Could not load this preview. Try again or download the file."),
  retry: "Retry preview",
  download: "Download", downloadFile: "Download file", close: "Close",
  notDownloaded: (name: string) => `${name} could not be downloaded. Select its link to try again.`,
  badPicture: "The image could not be decoded. Download the original file to inspect it.",
  noPreview: (name: string) => {
    const ext = name.split(".").pop()?.toLowerCase() ?? ""
    const app = ext === "docx" || ext === "doc" ? "Word" : ["xlsx", "xls", "xlsm"].includes(ext) ? "Excel" : ["pptx", "ppt"].includes(ext) ? "PowerPoint" : null
    return app
      ? `There is no preview for ${app} files here yet. Download it to open it in ${app}.`
      : "There is no preview for this kind of file. Download it to open it. Previews are shown for text, PDF and images."
  },
  pdf: {
    previous: "Previous page", next: "Next page", page: (page: number, all: number) => `Page ${page} of ${all}`, canvas: (page: number) => `PDF page ${page}`,
    out: "Zoom out", in: "Zoom in", rendering: "Rendering PDF…", retry: "Retry PDF preview",
    failed: {
      locked: "This PDF is password protected. Download the original file to open it locally.",
      damaged: "This PDF could not be opened. It may be damaged or password protected. Download the original file to open it locally.",
      page: "This PDF page could not be rendered. Download the original file to open it locally.",
    },
  },
}

export type FileWords = typeof en
export const FILE_WORDS: FileWords = en

export const FILE_WORDS_CS: FileWords = {
  preview: name => `Náhled: ${name}`,
  loading: "Načítá se náhled…",
  notLoaded: (_, tooLarge) => tooLarge ? "Soubor je na náhled příliš velký. Stáhněte si ho a otevřete v zařízení." : "Náhled se nepodařilo načíst. Zkuste to znovu nebo si soubor stáhněte.",
  retry: "Zkusit znovu",
  download: "Stáhnout", downloadFile: "Stáhnout soubor", close: "Zavřít",
  notDownloaded: name => `Soubor ${name} se nepodařilo stáhnout. Zkuste to znovu.`,
  badPicture: "Obrázek nejde zobrazit. Stáhněte si původní soubor.",
  noPreview: () => "Tento druh souboru tu nejde zobrazit. Stáhněte si ho a otevřete v zařízení.",
  pdf: {
    previous: "Předchozí strana", next: "Další strana", page: (page, all) => `Strana ${page} z ${all}`, canvas: page => `Strana PDF ${page}`,
    out: "Oddálit", in: "Přiblížit", rendering: "Vykresluje se PDF…", retry: "Zkusit znovu",
    failed: {
      locked: "Toto PDF je chráněné heslem. Stáhněte si ho a otevřete v zařízení.",
      damaged: "Toto PDF se nepodařilo otevřít. Může být poškozené nebo chráněné heslem. Stáhněte si původní soubor.",
      page: "Tuto stranu se nepodařilo zobrazit. Stáhněte si původní soubor.",
    },
  },
}
