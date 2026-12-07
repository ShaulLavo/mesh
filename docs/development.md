# Development

Mesh is a Go module (`go 1.27.4`). Read [Architecture](concepts/architecture.md) before you change anything structural, and the matching [ADR](adr/README.md) before you reopen a design choice.

## Build and test

```bash
go build -o mesh ./cmd/mesh
go mod tidy -diff
go test -race ./...
go vet ./...
./scripts/verify.sh
```

`scripts/verify.sh` is the integration suite. Any change to session lifecycle, attach or kill must keep it green, and behavior that needs protection gets a new script in `integration/`.

## Quality gates and hooks

Run `./scripts/gates.sh` for formatting, vet, golangci-lint, deadcode, ShellCheck,
Ruff, and the bootstrap and terminal dependency contracts. Go analysis targets
Linux/amd64 with CGO disabled so the checked-in baseline is independent of the
machine running it. The baseline checker uses `github.com/ShaulLavo/standards/go`
for schema validation, base-ref shrink enforcement, and the pinned `golangci-lint` binary.
Python 3 is needed for the existing release tools and the CI-only planted-violation proof.

From the repository root, install the pinned tools and hooks once:

```bash
mise install
lefthook install
```

`mise.toml` pins Go 1.27.4, ShellCheck 0.11.0, Lefthook 2.1.15, and Ruff 0.16.9.
`golangci-lint` is resolved from the pinned `github.com/ShaulLavo/standards/go`
module via `go run ./.gates golangci-bin`: if a binary matching the pinned version
is already on PATH it is reused, otherwise the pinned release archive is downloaded
and verified against its SHA-256 checksum. Use `mise exec -- lefthook install` if your shell does
not activate mise. CI verifies the ShellCheck, Ruff, and Lefthook release checksums.
Lefthook is a development tool, not a Go module dependency.

Pre-commit runs `gates.sh --fast`. It checks gofmt on staged Go files, vet and
golangci findings in their packages, and ShellCheck on staged shell files.
It inspects an isolated snapshot of the Git index, so unstaged changes cannot
hide staged violations or block an unrelated commit. Only Go,
ShellCheck, and Lefthook are needed in PATH for this hook. Missing or mismatched tools
fail with an install hint. Full scans alone enforce removal of stale baseline
entries because partial package graphs can omit cross-package findings.

Lefthook installs hooks in the common Git directory. The same installation
covers linked worktrees. `assert_lefthook_installed` makes a missing Lefthook
executable fail rather than silently skip checks. Each hook resolves its config and `scripts/gates.sh`
from the worktree where Git runs it. Pre-push runs the full gates command and
also requires Ruff. Full gates run in CI. Deadcode runs through
`go run golang.org/x/tools/cmd/deadcode@v0.49.0` without changing `go.mod`.

`.baselines/gates.json` records existing findings with reasons and occurrence allowances.
Go lint keys use file, rule, normalized diagnostic, and enclosing Go function, not a
source-line fingerprint. Diagnostic line numbers, complexity scores, and contextcheck
SSA closure ordinals are omitted; callee paths and literal digits remain significant.
Growth of an already-baselined complexity score is not ratcheted; new findings and
per-key finding-count growth still fail. Goconst uses only the literal within its file,
so a representative occurrence or reported count can change without churning the key.
ShellCheck and Ruff retain source-statement keys, preventing a fixed exception from
covering an unrelated replacement warning. Goconst and gocognit exclude `_test.go`;
dupl and all security linters still check tests, so repeated test setup belongs in a
shared helper or table case.
New findings fail. Fixed findings also fail until you run
`./scripts/gates.sh --update-baseline`. That command removes entries or reduces
counts, but refuses all additions without changing the baseline. Any new exception
needs a deliberate manual edit and a reason. `--report-dir DIR` retains raw tool
reports for inspection. `third_party/` is excluded from quality scans. Its SSH
patch contracts remain in the integration suite.

Run `./scripts/verify.sh` for the integration suite. It builds both test binaries
once and runs up to four tests concurrently, limited by available CPUs. Set
`MESH_INTEGRATION_JOBS` to choose a different concurrency limit. Each script gets
a scratch HOME and an allow-listed environment. The verifier resolves Go and
Python before replacing HOME. It preserves user-bus discovery so Linux scope
checks cannot silently skip coverage, plus `MESH_TEST_ZSH` and `MESH_SHORT_TMP`.
The initial binary builds keep effective Go module policy, proxy settings, CA
trust, and an absolute netrc path for dependency downloads. Those build-only
settings do not reach tests. Fixtures set any provider or proxy settings they
need. Standalone agent scripts also scrub inherited settings and pin Python
through their shared fixture. Use the verifier to isolate the full shell-script
environment.

The verifier's controller, `scripts/verify_runner.py`, runs setup, both builds and
every script as an owned command: on Linux, a child-subreaper owner joins every
process the job starts before it deletes the job's scratch root. The controller
never signals a job. INT, TERM or HUP cancels the run: the first signal decides the
exit status, every owner gets one cooperative signal round and then kills, and the
run root is deleted only after every owner and launcher has exited. A job whose
exit is not proved within its deadline keeps the run root, and the verifier names
it. Terminal and SSH fixtures enter their cleanup on the first termination signal
and finish it, or keep their root, within one bounded allowance. Running one
script directly gives the same ownership without a budget. Other platforms refuse
before creating anything, because this ownership needs Linux child subreaping.

## Installed update proofs

Installed correctness tests assert source and image signatures, original process
and session identities, command bytes, successful update and rollback, complete
worker groups and format readers, and verified cleanup. Elapsed durations are
reported in `fixture-clock.json` and job logs. They do not decide acceptance.

Each fixture has a 20-minute hang cap and a separate two-minute final cleanup
cap. Operations and child processes share the original absolute monotonic
work deadline. `fixtures.installed_clock.parent_deadline()` returns nanoseconds;
`timeout()` returns remaining seconds. `handoff_environment()` passes the deadline
through `MESH_FIXTURE_DEADLINE_NS`; child dispatch enters `inherited_handoff()`.
Cleanup uses `cleanup_handoff()` to replace an expired work deadline once for
the teardown owner and pass the same endpoint to every child stop.
Polling may use shorter intervals, and process termination uses a short TERM
grace before KILL. Neither grants a new work deadline. Product expiry,
cancellation and predecessor soak rules retain their functional checks.

Prepared proofs build once for each native platform and chain or waypoint case.
Three consumers run every authoritative group in their complete profiles, with
all original format readers in the waypoint `none` profile. The aggregate
rechecks exact bundle bytes, provenance, state identities and the full union.
Inputs remain retained when owner absence or cleanup cannot be established.

## Docs

`docs/reference/cli.md` is generated. After you change a command, flag or help text, regenerate it:

```bash
python3 scripts/gen-cli-reference.py > docs/reference/cli.md
```

Record a decision whose reason is not obvious from the code in `docs/adr/`. Working notes belong in `.internal/`, not `docs/`.
