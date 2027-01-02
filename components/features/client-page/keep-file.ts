export const nameOf = (path: string) => path.split("/").pop() || path

/** Always a download and never a page of ours, whatever type the author chose. */
export function keep(bytes: ArrayBuffer, name: string) {
  const url = URL.createObjectURL(new Blob([bytes], { type: "application/octet-stream" }))
  const link = document.createElement("a")
  link.href = url; link.download = name; link.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}
