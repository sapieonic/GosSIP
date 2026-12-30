#!/usr/bin/env python3
"""Validates every api/fixtures entry in index.json against its schema, plus cross-checks."""
import copy, json, pathlib, re, sys
import yaml
from jsonschema import Draft202012Validator, FormatChecker
from referencing import Registry, Resource
from referencing.jsonschema import DRAFT202012

API = pathlib.Path(sys.argv[1]).resolve()
FIX = API / "fixtures"


def uri(p: pathlib.Path) -> str:
    return p.resolve().as_uri()


resources = []
for p in sorted((API / "schemas").glob("*.json")):
    resources.append((uri(p), Resource.from_contents(json.loads(p.read_text()), default_specification=DRAFT202012)))
openapi = yaml.safe_load((API / "openapi.yaml").read_text())
resources.append((uri(API / "openapi.yaml"), Resource(contents=openapi, specification=DRAFT202012)))
registry = Registry().with_resources(resources)

# Every schema file must itself be a valid 2020-12 schema.
for p in sorted((API / "schemas").glob("*.json")):
    Draft202012Validator.check_schema(json.loads(p.read_text()))


def validator_for(entry):
    if "schema" in entry:
        path, _, frag = entry["schema"].partition("#")
        ref = uri(API / path) + ("#" + frag if frag else "")
    else:
        ref = uri(API / "openapi.yaml") + entry["openapi"]
    return Draft202012Validator({"$ref": ref}, registry=registry, format_checker=FormatChecker())


index = json.loads((FIX / "index.json").read_text())["fixtures"]
indexed = {e["fixture"] for e in index}
on_disk = {p.name for p in FIX.glob("*.json")} - {"index.json"}
failures = 0
if indexed != on_disk:
    print("index/disk mismatch:", sorted(indexed ^ on_disk))
    failures += 1

for e in index:
    if "schema" not in e and "openapi" not in e:
        continue
    inst = json.loads((FIX / e["fixture"]).read_text())
    errs = sorted(validator_for(e).iter_errors(inst), key=lambda x: list(x.path))
    if errs:
        failures += 1
        for x in errs:
            print(f"FAIL {e['fixture']}: {list(x.path)}: {x.message[:200]}")
    else:
        print(f"ok   {e['fixture']:52s} -> {e.get('schema') or 'openapi.yaml' + e['openapi']}")

# Every error code has exactly one fixture and the right HTTP status.
fm = json.loads((FIX / "failure-mapping.json").read_text())
for code, http in fm["error_http_status"].items():
    f = FIX / f"error-{code}.json"
    ent = next((x for x in index if x["fixture"] == f.name), None)
    if not f.exists() or ent is None or ent.get("http_status") != http:
        print("FAIL error fixture missing or wrong status:", code)
        failures += 1

# Every externalValue in OpenAPI points at an existing fixture.
for m in re.finditer(r"externalValue:\s*(\S+?)\s*[}\n]", (API / "openapi.yaml").read_text()):
    if not (API / m.group(1)).exists():
        print("FAIL missing externalValue target:", m.group(1))
        failures += 1

# Every call outcome row uses statuses/reasons the schemas know (already asserted by generator) and
# every hangup fixture's (status, reason) pair appears in the failure mapping.
pairs = {(r["expect_status"], r["expect_reason"]) for r in fm["call_outcomes"]}
for e in index:
    if e["fixture"].startswith(("callback-hangup", "callback-inbound-status")):
        inst = json.loads((FIX / e["fixture"]).read_text())
        if (inst["status"], inst["reason"]) not in pairs:
            print("FAIL fixture outcome not in failure mapping:", e["fixture"])
            failures += 1

# Negative checks: the schemas really reject what they should.
def must_fail(desc, entry, inst):
    global failures
    if not list(validator_for(entry).iter_errors(inst)):
        print("FAIL negative check passed validation:", desc)
        failures += 1
    else:
        print("ok   negative:", desc)

load = lambda n: json.loads((FIX / n).read_text())
ent = {e["fixture"]: e for e in index}
x = load("ws-clear.json"); x["extra"] = 1
must_fail("consumer->edge clear with unknown field", ent["ws-clear.json"], x)
x = load("ws-media-from-edge.json"); x["payload"] = x["payload"][:-4]
must_fail("edge media payload not 160 bytes", ent["ws-media-from-edge.json"], x)
x = load("inbound-offer-response-reject.json"); x["sip_status"] = 302
must_fail("reject with a 3xx", ent["inbound-offer-response-reject.json"], x)
x = load("inbound-offer-response-stream.json"); x["stream_url"] = "http://x"
must_fail("stream_url not ws", ent["inbound-offer-response-stream.json"], x)
x = load("call-create-request.json"); x["to"] = "09812345678"
must_fail("to not E.164", ent["call-create-request.json"], x)
x = load("call-create-request.json"); x["sip_headers"] = {}
must_fail("unknown request field", ent["call-create-request.json"], x)
x = load("trunk-put-request.json"); x["auth"] = {"mode": "digest", "username": "u"}
must_fail("digest without password", ent["trunk-put-request.json"], x)
x = load("trunk-put-request.json"); x["auth"] = {"mode": "ip"}
must_fail("register with ip auth", ent["trunk-put-request.json"], x)
x = load("callback-hangup-busy.json"); x["status"] = "rejected"
must_fail("unknown status", ent["callback-hangup-busy.json"], x)
x = load("callback-hangup-busy.json"); x["occurred_at"] = "2026-12-08T10:15:06Z"
must_fail("timestamp without ms", ent["callback-hangup-busy.json"], x)
x = load("error-not_found.json"); x["error"]["code"] = "gone"
must_fail("unknown error code", ent["error-not_found.json"], x)
x = load("callback-edge-started.json"); del x["boot_id"]
must_fail("edge-started without boot_id", ent["callback-edge-started.json"], x)
x = load("callback-edge-started.json"); x["boot_id"] = "boot_1"
must_fail("edge-started with a malformed boot_id", ent["callback-edge-started.json"], x)
x = load("callback-ringing.json"); x["unknown_future_field"] = True
if list(validator_for(ent["callback-ringing.json"]).iter_errors(x)):
    print("FAIL edge->consumer payload should allow unknown fields"); failures += 1
else:
    print("ok   positive: edge->consumer payload accepts unknown field")

print("\nFAILURES:", failures)
sys.exit(1 if failures else 0)
