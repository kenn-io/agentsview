# Huma API Routes

The server API is registered with Huma route groups. Keep each route group
self-contained so OpenAPI ownership stays close to runtime behavior.

## File Ownership

- Put route registration, endpoint-specific input types, response wrapper types,
  enums, and handlers in the route group file that owns the path.
- Keep `internal/server/huma_routes.go` limited to shared Huma plumbing: API
  configuration, route registration helpers, common path/query inputs, error
  conversion, schema naming, SSE/write helpers, and middleware.
- Move a helper into shared plumbing only when at least two route groups use it
  and it has no domain-specific policy.
- Do not add new typed handlers to a catch-all API file. Add a new group file
  when a new API area does not fit an existing group.

## Compatibility Guardrails

When changing route registration or generated client contracts:

- Preserve existing paths, methods, status codes, response events, and content
  types unless the change is intentional and covered by tests.
- Add or update parity tests for JSON bodies, raw downloads, multipart imports,
  SSE terminal events, and error responses touched by the change.
- Run `bun run generate:api` from `frontend/` and verify generated output only
  changes when the OpenAPI contract intentionally changed.
- Keep generated frontend code under `frontend/src/lib/api/generated/`; it is
  marked as generated in `.gitattributes` and should not be hand-edited.

## Generated contract and clients

Run `bun run generate:api` in `frontend/` to regenerate the committed
[`openapi.yaml`](../../openapi.yaml), the Orval TypeScript client, and the
DoorDash Go client in `internal/apiclient`. The Go client covers CLI, service,
raw-sync, and remote transfer operations. `bun run check:api` checks all three
outputs for drift. The standalone `agentsview openapi --yaml` command prints the
same schema without opening an archive or starting a server.

Additions to the API keep the current `server.APIVersion`. Take the next version
when a change can break an existing client, such as removing a field, changing
its type, or adding a required parameter, or when a newer client would get an
error or a wrong result from an older server. The version check detects neither
case, so the author and reviewer must.

Only a new version needs a record in `cmd/agentsview/testdata/api_versions`.
Raise `server.APIVersion`, move any feature minimum the PR introduces to that
version, and run `make test-api-version` to get the contract digest. Name the
record `<version>-<contract digest>-<summary digest>` and put a trimmed one-line
summary in it. The summary digest is the SHA-256 of the summary without its
trailing newline: `printf %s "summary" | sha256sum`.

Keep every record from the target base. If the contract changes again before the
PR merges, replace the PR's own record at the same version. If another PR merges
the same version first, delete your record and rebase onto `main`. If your
change needed a new version, take the next one yourself, even if the check
passes without it.

Prek and CI run every rule in the shared `huma-check` linter at kit PR #84's
`efb469cee12d24fd52640ea05b03ced275bf4370` revision. The linter reads the Git
index, so stage changes before running it locally.

Use Huma's group type and literal prefixes when registering routes so the linter
can distinguish grouped routes from root paths. Archive and raw-sync clients use
generated operations with an unread-response transport to preserve streaming and
caller-owned response limits.

## Sync errors

Sync and resync SSE errors add `code: sync_running` for an active pass. Other
errors omit `code`, including failed or deferred processing. The `error` text
stays unchanged; older clients can ignore `code`.

## Collection nullability

AgentsView uses `encoding/json/v2`, which encodes a nil Go slice as an empty
JSON array. Server initialization sets `huma.DefaultArrayNullable` to `false`
before Huma builds the schema, so ordinary slice fields have the same
non-nullable array contract in OpenAPI 3.1 and on the wire.

- Use an ordinary slice for an array that may be empty but never null.
- Use an explicit nullable representation and `nullable:"true"` only when `null`
  is part of the wire contract.
- Use generated response types in stores and components. Do not cast a generated
  response to a handwritten wire type; fix the schema or add a typed adapter
  instead.
