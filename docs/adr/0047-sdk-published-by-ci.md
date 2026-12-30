# 0047. CI publishes the Node.js SDK

- Status: Accepted (amends [0045](0045-node-sdk.md) item 7: how a version gets to npm)
- Date: 2026-12-30
- Deciders: product owner, lead

## Context

ADR 0045 left a release of the SDK to a person who runs `npm publish`. That publishes whatever is in
their checkout, tested or not, needs an npm login on a laptop, and leaves no proof of where the
package came from.

## Decision

1. **The version in `sdk/node/package.json` is the release switch.** On `main`, the job `sdk-package`
   asks npm whether that version is there. If not, it packs it, and `sdk-publish` publishes it.
   Raising the version stays a decision made by hand, in a pull request.
2. **Jobs of the `ci` workflow, not a workflow of their own.** They need `sdk-node` and `sdk-node-e2e`, so
   what is published has been tested at the same commit, against the edge of the same commit.
3. **Trusted publishing, no token.** npm accepts the identity that GitHub gives to `ci.yml` in the
   environment `npm`, which admits only `main`. The published version carries a provenance attestation.
4. **The job with that identity installs nothing.** It downloads the packed file and publishes it. The
   development tools run in `sdk-package`, which has no rights beyond reading the repository.
   The file is handed over by its artifact id, not by a name that another job could take over.
5. **It fails closed.** No clear answer from npm fails the job instead of counting as "not published".
   As before, nothing of the SDK holds up a release of the edge.

## Consequences

- npm trusts a workflow only for a package that exists, so the package is created once by hand
  (`sdk/node/README.md`, "Releasing"). Until then `sdk-publish` fails on `main`; the release of the edge does not need it.
- The branch rule of the environment is part of the protection and lives in GitHub's settings, not in this
  repository. Without it, a push to any branch can publish. With it, whoever can merge to `main` can publish, so the
  approvals that `main` requires are the approvals of a release.
- The development tools of the SDK still build what is published. A compromised one could change the package, and the
  provenance would only prove that it came from this workflow.
- The two jobs run after every merge to `main`. When there is nothing to publish that is one request to npm.
- The tag `latest` always moves to the new version. npm refuses a pre-release, or a version lower than
  the current one, without a tag of its own; that would need a change here.

## Alternatives

- **An npm token in a secret.** It can leak, expires, and works from anywhere.
- **semantic-release for the SDK as well.** It would need its own tags and a rule for which commits
  count. The edge and the SDK share a history, and the SDK changes far less often.
- **Staged publishing**, where a person approves each version on npm. It guards against a stolen
  GitHub account, at the price of a manual step per release. It can be switched on later: `npm stage publish` in the job, and a trust
  that allows only that.

## References

- No prior art applies: this is about packaging, not SIP or RTP.
- [ADR 0045](0045-node-sdk.md), `.github/workflows/ci.yml`, `sdk/node/scripts/release-check.mjs`,
  `docs/security/threat-model.md` TB11.
- npm documentation: "Trusted publishing for npm packages", "Staged publishing".
