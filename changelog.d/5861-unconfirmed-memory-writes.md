- **Retrying an unconfirmed memory write could duplicate an entry or cause a conflict.**
  When the host records a write but cannot confirm it, the client now receives
  the original operation ID. For daily entries, the memory tool also returns
  the exact date and timestamp to reuse with the same entry on retry.
  If a replacement supplied only a content hash, the retry instructions
  include the original revision to send with that hash.
