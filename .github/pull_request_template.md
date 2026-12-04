<!--
The PR TITLE becomes the squashed commit subject and the changelog entry
for the next release, so it must be a Conventional Commit:

  <type>(<optional scope>): <lowercase subject>

Types: feat, fix, perf, refactor, docs, test, build, ci, chore, revert.
A breaking change is marked `type!:` and explained below.

A CI check enforces this. An unprefixed title is silently dropped from
the release changelog, which is why it is a gate rather than a
convention.
-->

## What this changes

<!-- What behaviour differs after this merges, and why. -->

## How it was verified

<!--
Name the commands you ran and what they reported. "Tests pass" is not
verification; `make test-api` green over N packages is.
-->

- [ ] `make lint`
- [ ] `make test`
- [ ] `make verify-generated`
- [ ] `make test-api` (if this touches the API, a controller or the webhook)
- [ ] `make test-integration` (if this touches `internal/linux`)
- [ ] `make test-e2e` (if this touches deployment or the CSI surface)
- [ ] If this is a release PR: ran `make deploy-manifests`, committed and
      pushed the result to this branch as a human push (release-please.yml
      explains why it can't be a bot commit). Skipping this leaves the tag
      this PR cuts permanently pointing a stale kustomize base at old
      images -- `main` gets a follow-up fix, the tag never does.

## Breaking changes

<!-- Delete this section if there are none. Otherwise: what breaks, and
     what an operator must do about it. -->
