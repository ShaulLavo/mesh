# 003. One attacher per session, steal on attach

Status: accepted
Date: 2026-08-29

## Context

Several clients attached to one session force a resize policy and an input policy. Mesh had neither, and a silent second attach is a bug if it takes a session away from someone.

## Decision

A session has at most one attached client. When a second client takes over, the first receives `stolen`. A window resume request succeeds only if the worker can attach the client to a detached session atomically.

The compact prompt and full picker sort sessions by latest activity. The compact prompt skips attached sessions when choosing the initial row. Picking an attached session opens the full picker on that session. Pressing `enter` there requests takeover. On a cached row `enter` tries a plain attach. A host's rows are cached until the refresh for this visit succeeds. If the host then reports the session as attached or ended, the picker opens on it again and says why, and `enter` takes over or recovers it from the live row.

## Alternatives considered

- **Multiple attachers with mirrored terminals.** Pair debugging would work, but every resize and keystroke would need an arbitration rule. Revisit when someone needs it.

## Consequences

There are no mirrored terminals. Opening a window cannot yank a session out of another window. A keybind that restores three sessions opens three windows, each of which offers what is still detached.
