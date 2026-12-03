# Contributing to KyDrive

KyDrive is the open-source personal and shared drive for the Ky suite. KyIdentity owns people and groups; KyDrive owns workspace permissions. Contributions must preserve authenticated service access, correct workspace scoping, and the survival of shared content across employee offboarding.

## Before contributing

Read [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) and [SECURITY.md](SECURITY.md),
the [README](README.md), and any AGENTS.md in the subtree you are about to
touch. Open an issue before proposing a feature larger than a bug fix or
documentation change.

Keep changes small, reuse existing code, and fix the shared root cause rather
than the reported symptom. New non-trivial logic ships with a runnable test or
self-check.

## Security requirements

- Every file and workspace operation is authorized against the authenticated identity and the workspace's owner or group.
- Shared files belong to organization workspaces and survive offboarding; do not tie their ownership to a single personal account.
- Destructive actions — trash, permanent delete, quota purge — require an explicit action and respect trash and versioning.
- Do not add telemetry, phone-home, analytics, or unconfigured third-party
  services.
- Do not add silent security fallbacks; fail closed with a readable error and a
  remediation step.
- Name and document any security trade-off in [SECURITY.md](SECURITY.md) before
  it merges.

## Verification

Run the checks that apply to the files you changed, and the repository's
full required checks before hand-off. Record the exact commands and their
results in the pull request.

The existing CI `checks` job runs `FuzzParseCells` and `FuzzParseTrustedProxies`
for 10,000 inputs each with two workers. Repeat its two fuzz commands locally for
configuration-parser changes. The harness bounds strings to 4 KiB and retains
failure inputs; it complements the full race suites.

## AI attribution

AI-assisted contributions are welcome; undisclosed ones are not. Disclose
material AI assistance in the pull request — the tool, what it changed, and what
you personally ran, read, and verified — and add a commit trailer naming any
tool that materially contributed. You are the author of the code you submit for
every purpose, regardless of how it was produced.

## Pull requests

Branch off `main` with a focused name, and use a Conventional Commit subject
(`fix:`, `feat:`, `docs:`, `refactor:`, `test:`, or `chore:`). The pull request
explains why the change exists, the verification performed, the security impact,
and any known limitations.

Every pull request gets an adversarial review pass; see
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md#hostile-reviews-are-about-code-never-people)
for what that is and the boundary it keeps.

## Licence

KyDrive is licensed under the MIT License. See [LICENSE.txt](LICENSE.txt).

