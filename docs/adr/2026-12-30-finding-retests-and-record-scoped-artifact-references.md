# Finding Retests and Record-Scoped `artifact:<id>` References

Date: 2026-12-30

## Status

Accepted

## Context

When a client remediates a finding and asks for verification, researchers need to record one or more chronological retests—each with a verdict, timestamp, Markdown note, and retest traffic—without mixing retest traffic into the finding's original proof-of-concept requests. At the same time, finding write-ups, treatment plans, retest notes, and test case notes are authored as Markdown and frequently need to reference uploaded screenshots or supporting files inline, both in Marasi App and in exported Markdown reports.

Adding a third parent foreign key on `artifacts` for individual retests would complicate artifact ownership, deletion semantics, and cross-retest reuse (for example, comparing an original screenshot in a retest note) while giving researchers little benefit over keeping artifacts owned by the finding.

## Decision

1. **Retests belong exclusively to findings.** Retests are stored in `finding_retests` (`id`, `finding_id`, `status`, `note`, `tested_at`, `created_at`) and `finding_retest_requests` (`retest_id`, `request_id`), ordered deterministically by `(tested_at ASC, id ASC)`. Canonical statuses are strictly `Fixed`, `Partial`, and `Vulnerable`. Findings have no stored remediation status column; current remediation status is derived from the latest retest.
2. **Artifacts stay owned strictly by one finding or one test case.** The `artifacts` table and its two-way parent constraint are unchanged. Retests do not own artifacts.
3. **Record-scoped `artifact:<id>` Markdown references.** Any Markdown field on a finding (`WriteUp`, `TreatmentPlan`, or a retest's `Note`) or on a test case (`Note`) may reference that record's own artifacts using `![caption](artifact:<id>)` or `[label](artifact:<id>)`.
4. **Safe report-time resolution.** During report rendering (`resolveArtifacts` in `report/artifact_refs.go`, used by `report/default_template.md`), `artifact:<id>` references are resolved strictly against the current record's `Artifacts` list, leaving fenced code blocks and inline code spans untouched:
   - Image artifacts resolve to inline `data:<mime>;base64,...` URIs.
   - Non-image artifacts resolve to safe filename text.
   - Missing or foreign-record artifact IDs resolve to a safe `[Missing artifact]` placeholder without leaking other records' artifacts or failing export.
   - The finding's and test case's `### Artifacts` sections remain intact.

## Consequences

- Original finding evidence (`finding_requests`) stays cleanly separated from retest verification traffic (`finding_retest_requests`), while Ledger `finding` queries match pairs from either table and search retest notes.
- Deleting a finding cascades cleanly across its retests and retest traffic links; deleting a traffic pair cascades out of `finding_retest_requests`.
- The same Markdown prose renders consistently offline in Marasi App and in self-contained exported reports without duplicating artifacts onto retests.
