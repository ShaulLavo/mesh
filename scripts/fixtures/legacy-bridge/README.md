# Final legacy hop

The bridge candidate is the tested main commit that runs `.github/workflows/release.yml`.
The workflow checks out the legacy release tools at `e18ba83d8432fff9aa5355cccca7ae624bc441ab`.
It compiles the old Go tools from that clean checkout and applies `legacy-tools.patch` to
the disposable scripts. The candidate checkout stays clean. The legacy signer verifies the
original release workflow identity on main. The pinned boundary tool embeds only the legacy
Goose files, so the transition proofs pass it `-migrations` with the bridge checkout's
`db/migrations`. Every boundary, fault and rollback then runs the SQL the bridge ships.

The old graph requires an updater marker for every admitted destination. For this release the
marker identifies the epoch that can install the bridge. Native probes bind the marker to
the candidate's `version --json` output and exact archive digest. The pinned tests run the
old helper through rollback and through a signed managed update. For the final hop they
require a committed journal and ledger, the predecessor helper still running, clear
activation gates, and preserved workers. Direct adoption from pre-updater installations
requires a helper from the target, so hosts below the managed updater floor use the installer
or first settle on a managed legacy release.

## Owner checkpoints

- Configure the `mesh-legacy-bridge-publication` GitHub environment with ShaulLavo as a
  required reviewer and allow self-review. Set the repository variable `MESH_UPDATE_PUBLIC_KEY`
  to the base64 Ed25519 public key provisioned on the fleet.
- After dispatch from tested main, wait for the native jobs and the pending publication
  review. Download the run's `bridge-signing-input` artifact for the reserved tag and
  attempt. Sign the exact `mesh-update-v2.json` bytes offline. Upload that manifest, its
  64-byte raw signature as `mesh-update-v2.sig`, and the three raw executables to the
  reserved draft. Approve the environment deployment only after the upload.
- This bridge ships schema 19. Migration 18 refuses a database that still has hosted MCP
  definitions or instances, and a daemon started with `--apps` imports legacy app state.
  Before a host becomes eligible, export and remove its hosted MCP services, keep `--apps`
  hosts manual until their hosting cutover, and take a verified private SQLite backup with
  the executable and effective service definition. The old helper restores only the
  executable, so recovery from a rolled-back hop restores all three together.
- Finalization requires the owner approval record. It verifies the five assets downloaded
  by immutable ID against the captured, tested archives and verifies the exact combined
  inventory again before publishing. Retire the old helper on each host only after its own
  transaction settles. All four hosts must be settled before a new-style successor.

## Threat model and non-goals

The gates reject a wrong run or checkout, modified binaries, unsigned or mismatched
side assets, and an added, replaced or removed draft asset. The repository's protected
main, GitHub-hosted workflow and the owner's offline key are trusted. The workflow handles
one bridge release. Live host settlement, helper retirement and verification of the
successor's service restart are separate owner-controlled steps.

## Local verification

From the bridge worktree, build `./cmd/mesh-update-assets` and pass its path to
`node scripts/fixtures/legacy-bridge/check.mts /path/to/mesh-update-assets`. The fixture uses
Node 22.18 or newer, generates its own Ed25519 key, and supplies a local `gh` stub.
