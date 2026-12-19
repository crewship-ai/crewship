package ratelimitcfg

// MaxWorkbookMiB bounds a compressed GridCraft workbook, including edits to an
// existing file. The technical ceiling leaves room in the default 320 MiB
// in-flight upload budget. The configured limit for new uploads can be lower.
const MaxWorkbookMiB = 256
