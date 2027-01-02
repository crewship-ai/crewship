import { Code2, File, FileImage, FileText, Grid2x2, type LucideIcon } from "lucide-react"

/** The icon of a file by its extension (ref 03): sheets, documents, code, images, anything else. */
export function fileKindIcon(name: string): LucideIcon {
  const ext = name.includes(".") ? name.split(".").pop()!.toLowerCase() : ""
  if (["xlsx", "xls", "xlsm", "csv", "tsv", "ods"].includes(ext)) return Grid2x2
  if (["pdf", "doc", "docx", "md", "txt", "rtf", "odt", "html", "htm"].includes(ext)) return FileText
  if (["png", "jpg", "jpeg", "gif", "webp", "svg"].includes(ext)) return FileImage
  if (["py", "js", "ts", "tsx", "jsx", "sh", "go", "rb", "sql", "json", "yaml", "yml", "toml", "r", "ipynb"].includes(ext)) return Code2
  return File
}
