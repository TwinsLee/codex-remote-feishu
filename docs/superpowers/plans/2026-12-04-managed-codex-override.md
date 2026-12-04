# Managed Codex Explicit Binary Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let an explicitly started test process use a verified patched Codex without the managed updater selecting an official replacement.

**Architecture:** Read `CODEX_REMOTE_MANAGED_CODEX_BINARY` from the supplied child environment before normal selection/update. Verify the absolute executable path using the existing bounded version probe; an invalid explicit choice returns an error. Without the variable, keep the existing stable-channel policy.

**Tech Stack:** Go, existing codexmanaged/daemon/wrapper boundaries, isolated filesystem and process environment.

**Spec:** User-approved explicit-candidate proposal, 2026-12-04. Scope covers implementation and isolated validation; deployment, live configuration/service changes and maimai operations are excluded.

## Global Constraints

- Work in the existing branch/directory; preserve pre-existing AGENTS.md and Codex source changes.
- No credentials, model requests, live service operations or network downloads in tests.
- Reuse build caches; use a disposable non-Git source export, independent HOME/CODEX_HOME/config and OS-enforced live-path write protection.
- An explicit empty, relative, missing, invalid or timed-out path fails rather than falling back. Only an absent variable disables the override.
- This is a process-environment override for managed daemon-owned headless children, not a persisted setting or a per-bot policy.

## Review Focus

- Same/newer private official releases and fresh update records must not override the explicit candidate.
- Broken configured defaults or an updater-held lock must not interfere with a valid explicit candidate.
- Supplied environment wins over the test runner's environment; duplicate entries follow child-process last-value semantics.
- Daemon prewarm and owned wrapper launch/relaunch must select the same candidate; external clients retain existing behavior.
- Invalid explicit choices must preserve existing releases/current children; removing the override restores default policy.

## Task 1: Explicit candidate selection

**Files:** Create `internal/app/codexmanaged/override.go`, `override_test.go`; modify `ensure.go`, `select.go`.

**Interfaces:** `BinaryOverrideEnv` names the opt-in. `explicitBinary(ctx context.Context, env []string) (string, bool, error)` returns a verified selection or an explicit error when enabled; existing public signatures stay unchanged.

- [x] Add failing public EnsureWithEnv/SelectWithEnv tests for explicit precedence, no updater writes/waits, invalid paths/version, deadline/cancellation and environment isolation.
- [x] Run the focused tests in isolation and record the expected RED result.
- [x] Add the shared helper and invoke it before default-path resolution/updater handling.
- [x] Run the package tests and verify GREEN; unset retains existing behavior. The existing loopback proxy test is excluded by the no-network sandbox; the real-install integration remains opt-in and was skipped.

## Task 2: Boundary validation and documentation

**Files:** Extend managed Codex daemon/wrapper tests; update `docs/general/remote-surface-state-machine.md`, `docs/implemented/session-handoff.md` and this plan.

**Interfaces:** Existing `warmManagedCodex` and `selectCodexChildBinary` receive the process environment unchanged. Production caller changes are not expected.

- [x] Add daemon/wrapper tests for the real selector, startup identity, retained current runtime on failure and exclusion of external clients.
- [x] In isolation, use the real patched candidate for daemon prewarm and owned wrapper launch/relaunch; verify binary path and bootstrap, without starting a model turn.
- [x] Verify releases/rollback artifacts survive selection and removing the override restores default selection. Real native counterparts passed release-rename and official-selection restoration in isolation; service-level deployment rollback remains untested.
- [x] Document how to opt in, unset and follow upstream versions; clearly distinguish isolated acceptance from deployment/network efficacy.
- [x] Audit the relevant remote state-machine section and failure exits; 46 distinct top-level tests passed, including the explicitly supplied native candidates. Windows was not executed.
- [x] Obtain one independent final review; no blocking issue found.
- [ ] Run required pre-commit checks, preserve protection fingerprints, clean owned temporary files, commit and push via safe-push. Do not deploy.
