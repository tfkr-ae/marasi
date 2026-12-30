# Record the assessment

<!-- shared: records -->

"Add it to the Logbook" means a test case or a finding: the GUI's Logbook shows both together.

1. Look in `test_case_list` and `finding_list` for a record of the same thing, and update that one instead of adding a second.
2. Create the test case with `test_case_create`, whether or not the target was vulnerable, with its pairs in `requests`.
3. If you confirmed a vulnerability, call `finding_create` with `test_case_id`, the full CVSS vector, the severity that matches its score, and the proof in `requests`.
4. Attach screenshots and other files to either record with `artifact_upload_to_finding` or `artifact_upload_to_test_case`, and cite them in Markdown fields with `artifact:<id>`.
5. Record remediation checks on a finding with `finding_retest_create` (status `Fixed`, `Partial`, or `Vulnerable`, with retest pairs in `requests` or linked via `finding_retest_link`).
6. Read the finding back with `finding_get`. It is done when `items` holds the request that triggers the behaviour, the response that shows it, and any normal pair it is compared with.

A launched request is a pair too, so pass its launch id as evidence. A pair that is evidence can still be deleted by a bulk delete.

For a report, run `report_export` last. It is a draft until you say otherwise. Open the file and check that every finding is in it.
