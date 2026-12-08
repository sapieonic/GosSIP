# Contract tooling

Python 3 scripts used to produce and check the files in `api/`. They are a convenience for
contract authors; the Go conformance suite (`test/conformance`) is the check that runs in CI.

| Script | What it does |
|---|---|
| `signing_vectors.py` | Regenerates `fixtures/signing-vectors.json` and self-checks it with a reference verifier. |
| `failure_mapping.py` | Regenerates `fixtures/failure-mapping.json` from the rules in `failure-mapping.md`. |
| `make_fixtures.py` | Regenerates the example fixtures. |
| `validate.py <api-dir>` | Validates every fixture against its schema (needs `pip install jsonschema`). |

`scripts/check-contract-tools.sh` (also `make contract-tools` and a CI step) regenerates every fixture with these scripts and fails if any committed fixture differs, so edit the generator together with the fixture.
