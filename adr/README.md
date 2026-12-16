# Architecture Decision Records

This directory contains Architecture Decision Records (ADRs) for engineering
decisions that are significant, hard to reverse, or span multiple subsystems.

ADRs are internal engineering documents. They are not part of the published
Mintlify user documentation under [`/docs`](../docs) and must not be linked
from there.

## Conventions

- Numbered sequentially with zero-padded four-digit prefixes:
  `NNNN-kebab-case-title.md`. Numbers are never reused.
- One decision per record. A superseded record stays in place and is marked
  `Superseded by ADR-XXXX` rather than rewritten.
- Use the template in [`0000-template.md`](./0000-template.md).
- Write in English, matching the rest of the repository.
- Include enough verified technical detail that the record stands alone:
  external protocol facts, endpoint names, and the date they were checked.
- Status flow: `Proposed` → `Accepted` → (`Deprecated` | `Superseded`).
