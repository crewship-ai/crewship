# PdfCraft adapter fixtures

Written for these tests; no third-party content.

- `invoice.pdf`: `python3 make_invoice.py invoice.pdf` (two pages, the payment terms on page 2).
- `form.pdf`: the AcroForm sample of the Craft handover (text, check box, radio group, combo box).
- `smlouva-splatnost.pdf`: the QA sample contract of the Craft agent tools run (`craft-native/qa-samples`), one page, section "2. Splatnost"; written for the QA run.
- The others are what the pinned PdfCraft (storytold/pdfcraft 1955e5635f37, `pdfcraft-cli run --script`) saved:
  - `invoice-highlight.pdf`: `invoice.pdf` + two `comment_add` highlights on page 2, `doc_save` in place (incremental).
  - `invoice-page-deleted.pdf`: `invoice.pdf` + `page_delete` page 2, `doc_save` in place (PdfCraft rewrites it in full).
  - `signed.pdf`: `invoice.pdf` signed by `sign_document` with a throwaway self-signed P-256 ID (`sign_id_create`, not kept).
  - `signed-highlight.pdf`: `signed.pdf` + one highlight, saved incrementally; the signature stays intact (comments are permitted).
  - `signed-text-replaced.pdf`: `signed.pdf` + `text_replace`, saved incrementally; the signature reports a change it does not permit.
  - `signed-form.pdf`: `form.pdf` signed the same way, visibly on page 1, with another throwaway ID.
