# zenfra_stack: an in-place source change the API accepts, in one mutation

Revision 3, 2026-12-18. Approach agreed in a design round before writing:
one logical mutation per apply through one selected endpoint for the routed
attributes (source alone → the source route with the `{"source": ...}`
wrapper, any other routed attribute → one general PUT that carries the
source too), changed fields only, no 403 fallback, GetStack read-back kept;
after a write error a best-effort refresh records the API state it observes;
the guarantee is stated narrowly (decision 3). Review round 1: change (two
findings: the Overview promised more than decisions 3, 7 and 11 deliver; the
read-back diagnostic had no branch for an apply that wrote nothing); round 2:
ship (one editorial note taken in: the CLAUDE.md row says the general PUT
carries `source` only when it changed).

## Overview

A `terraform apply` that changes a stack's `source` in place (a new branch,
path or URL; `source.type` replaces the stack) fails with
`400 invalid_source: invalid source type`, so a customer cannot move a stack
to another branch or directory without destroying it. The provider has done
this since its first commit.

Two defects, one function:

1. `SetStackSource` sends the bare source (`{"type": ..., "raw_git": ...}`)
   to `PUT /api/v1/stacks/{id}/source`. The API reads `{"source": {...}}`.
2. `Update` makes two writes: the source first, then the general
   `PUT /api/v1/stacks/{id}` for the other attributes. If the second write
   fails, the first is saved: half of the change is applied. Today defect 1
   hides defect 2 (the first write always fails, so the second never runs);
   a fix of the wrapper alone would make the half-write real.

After the fix, an in-place source change alone is one logical mutation
through the source route (Write on the stack's space is enough, as for the
dashboard). A source change together with any other routed attribute
(decision 1) is one logical mutation through the general PUT, which the API
saves in one document update (Admin on the stack's space). The provider
never sends a second mutation for the same apply and never retries a
refusal through the other route (the client's own retries of one request
are unchanged, decision 3). After a write error, a best-effort refresh
records the API state it observes when the API answers; otherwise the prior
state remains and the next refresh corrects it. The state is not promised to
equal the server's current state in every case (decision 7).

Out of scope: the `worker_pool_id` removal bug (decision 10) and the
`space_id` change bug (decision 11), each a separate issue; exposing
triggers (#21); the acceptance fixture branch (#27); any API change; the
client's retry policy.

## Context (from discovery)

Provider, main at 6328ac6:

- `internal/zenfraclient/stacks.go:111-116` `SetStackSource` passes the
  `StackSource` value as the body. No test covers it.
- `internal/resource/stack/stack_resource.go:404-427` source write first,
  `:429-494` base fields and the general PUT, `:496-504` GetStack read-back.
  The `stackClient` interface is at `:38-44`.
- `source.type` has `RequiresReplace` (`stack_resource.go:135-137`): a
  raw_git↔vcs switch is a replacement, never an Update.
- `UpdateStackRequest.Source *StackSource` already exists
  (`internal/zenfraclient/types.go:208`); nothing sets it.
- `stack_resource.go:443-446`: removing `worker_pool_id` sends nil with
  `omitempty`, so the field is absent (decision 10).
- The framework seeds the Update response with the prior state
  (terraform-plugin-framework v1.19.0
  `internal/fwserver/server_updateresource.go:102-105`) and returns whatever
  the response state holds, also with an error (`:153-154`, before the error
  return at `:173`): an early return keeps the prior state, and a state set
  on an error path reaches Terraform.
- `space_id` is Required without `RequiresReplace` (`stack_resource.go:75-78`)
  and `Update` never sends it; the API's update request has no `space_id`
  and the repository treats it as immutable (decision 11).
- The routed attributes are the ones `Update` compares and sends: `name`,
  `worker_pool_id`, `allow_public_pool`, `iac`, `labels`, plus `source`.
  `state_management` is refused on change by its plan modifier; the computed
  attributes are never compared.
- The client retries network errors and 429/502/503/504
  (`internal/zenfraclient/client.go:94-145`).
- Test harness: `stack_labels_test.go` has `fakeStackAPI` (records write
  bodies, serves `POST /stacks`, `PUT /stacks/stack-1`, `GET`),
  `newLabelsHarness`, `labelsFixture`, `modelWithLabels` and `runUpdate`.
  `runUpdate` seeds the response with an EMPTY state, unlike the framework.
- Acceptance: `stack_resource_acc_test.go` builds its config with
  `testAccStackConfig(name, mode)` from `accSourceURL`, `accSourceRef = "main"`
  and `accSourcePath = "simple"`; it has `captureID`/`idChangedFrom`. The
  fixture repository has `simple/` and `longrun/` on `main` (#27). Nothing in
  CI runs `make testacc`.

API, zenfra-cloud main at 599d13ec (read, not changed):

- `zenfra-api/internal/service/stack_source_service.go:33-35`
  ``SetSourceRequest{Source models.StackSource `json:"source" binding:"required"`}``.
  validator v10.30.6 skips `required` on a non-pointer struct
  (`validator.go:177`), so a bare body binds an empty source, `Validate`
  refuses the empty type, and the handler answers 400 `invalid_source`
  (`handler/source_errors.go:49-51`).
- The source route answers `{source, triggers}`, not the stack
  (`handler/stack_source.go:109-112`).
- General PUT: `handler/stack.go:250-274` (`source` is a pointer, absent =
  unchanged), `applyUpdateRequest` `:535-580`, `validateAndApplySourceUpdate`
  `:509-529`, one `UpdateOne` in `repository/stack.go:446-497`.
- Permissions: `stack.source_write` needs Write, `stack.update` needs Admin
  (`internal/authz/catalogue.go:161,167`). zenfra-docs
  `docs/concepts/space-access.md:27` says Write can "change the source".
- Both routes switch both trigger switches off for every raw_git source they
  write, not only on a switch to raw_git (`handler/stack.go:523-527`,
  `repository/stack.go:464-474`, `service/stack_source_service.go:218-220`,
  persisted for the source route at `repository/stack.go:1247-1248`).
  A raw_git stack cannot have them on (enabling needs VCS), so an in-place
  raw_git edit writes false over false. Harmless, but reached.

Reproduced on main with two scratch tests loaded through `go test -overlay`
(the checkout untouched): a ref change `main`→`dev` sends body keys
`[type raw_git]` and gets `400 invalid source: invalid source type`; a
ref+name change makes one write, to the source route, and stops at the
same 400. Checked against the real binding as well: a scratch test in
`zenfra-api/internal/service` (overlay, zenfra-cloud untouched) binds both
bodies through gin into `SetSourceRequest` and runs `Validate`. The bare body
fails with `invalid source type: must be raw_git or vcs`. The wrapped body
`{"source": {...}}` passes.

## Settled decisions

1. **One write per apply, one selected endpoint.** Route by semantic change
   (plan vs state per attribute), never by what the request happens to
   serialise. The routed attributes are exactly `name`, `worker_pool_id`,
   `allow_public_pool`, `iac`, `labels` ("other attributes") and `source`;
   computed attributes (`updated_at`, `updated_by`, ...) are unknown in the
   plan and never count as a change, and `space_id` is decision 11.
   - source changed, no other attribute changed → `SetStackSource`
     (`PUT /stacks/{id}/source`, `{"source": {...}}`);
   - any other attribute changed (with or without the source) → one
     `UpdateStack` carrying the changed attributes plus `source` when it
     changed;
   - neither changed (only `space_id` can bring that about) → no write.
   Reason: the general PUT is one `UpdateOne`, so the provider can no longer
   create a half-applied change; the source route keeps a Write-role key able
   to change the source alone, as the API and zenfra-docs allow. Same rule as
   the zenfra-cli decision for zenfra-cloud#1097.
2. **No fallback.** A 403 (or any error) on the selected route is returned as
   is; the provider never retries through the other route. A 403 from the
   general PUT that carried the source adds one sentence to the diagnostic:
   a source change together with other attributes needs Admin on the stack's
   space; a source change alone needs Write.
3. **The guarantee, stated narrowly.** One write removes the half-write the
   provider itself created. It is not concurrency isolation: the API's general
   Update writes name, worker pool, public pool and IaC from its own snapshot
   whatever the body says (`repository/stack.go:446-455`), so a concurrent
   change to one of those can be lost; that is the API's, not this fix's.
   It is not exactly-once: the client retries network errors and
   429/502/503/504. Neither the code comments, the diagnostics nor the PR
   claim more.
4. **Changed fields only in the general PUT**, as today. Sending every field
   would push the Terraform snapshot back over fields with their own write
   intent (source, labels) for no gain.
5. **Build everything before the first network call.** The source object,
   IaC object and labels list are decoded and validated (all diagnostics)
   before either route is called; a decode error makes no write.
6. **Read back with GetStack, as today, on both routes.** The source route
   does not return the stack, and one read-back path is simpler than merging
   a write response into state.
7. **After a write error, a best-effort refresh.** A failed write does not
   always mean nothing was saved (a 200 whose body does not decode, a
   network error after the API committed, a retried request). So on any
   write error, a 403 included, `Update` makes one more `GetStack` client
   call (one call, not one HTTP request: the client retries it too) with
   the same request context, so cancellation is respected:
   - it answers: the state is set from it (`mapStackToState` with the prior
     labels as the null/empty hint) and the original write diagnostic is
     kept. Terraform saves a state returned with an error;
   - it fails: the state stays prior (framework seed), and the diagnostic
     adds that the state could not be refreshed and the prior state was
     kept; the next refresh corrects it.
   Implementation caution: once the write error is appended,
   `resp.Diagnostics.HasError()` stays true, so the recovery path checks the
   diagnostics of its own mapping before `State.Set`, not
   `resp.Diagnostics.HasError()`; the malformed-200 test catches a recovery
   cut short this way. This improves what the state records; it does not
   make it equal the server's state in every case (a failed refresh, a
   concurrent writer after the GET). Cost: one client call on the error
   path only. No detached context, no change to the retry policy. Ruled
   out: prior state on every error, because for an ambiguous write it would
   claim the old source while the API holds the new one.
8. **Diagnostics do not claim what was or was not saved unless it is known.**
   `Update` records whether a write completed successfully and branches on
   it:
   - write refused or failed: "Error Updating Stack" / "Error Updating Stack
     Source", text neutral ("did not complete"), never "nothing was saved";
     then decision 7;
   - write succeeded, read-back failed: "Error Reading Updated Stack", text
     says the update was saved and the next refresh reads it; state prior;
   - no write (no routed attribute changed, decision 11), read failed:
     "Error Reading Stack", no claim that anything was saved; state prior.
9. **Documentation.** The `source` description says: changing `type`
   replaces the stack; any other source change is in place, and needs Write
   on the stack's space when it is the only change in the apply, Admin when
   other attributes change in the same apply. `make docs` regenerates the
   registry page, which is published with the provider release that carries
   the fix. No zenfra-docs change. Reasons: the workspace documentation rule
   (workspace `CLAUDE.md`, "Customer documentation") covers zenfra-cloud and
   zenfra-fe changes; the provider's customer documentation is its versioned
   registry page, generated from the schema (as in the zenfra-cloud#1001
   plan); and the Terraform paragraph of `docs/concepts/space-access.md`
   describes authentication and scope, not how the provider routes an
   update, so no claim there is wrong or incomplete after this fix. The PR's
   `Customer docs` line names the registry page; it is not an unqualified
   `none`.
10. **`worker_pool_id` removal stays out.** Removing it sends nil with
   `omitempty`; the API keeps the pool (it clears only on `""`,
   `handler/stack.go:472-473`) and the read-back contradicts the plan. Same
   function, different bug: a separate issue. The route rule of decision 1
   still classifies "source + pool removal" as a general-PUT change (the pool
   attribute changed), and no test or text claims that combination works.
11. **`space_id` change stays out.** Changing it plans an in-place update
   that sends nothing for it (the API has no way to move a stack), so the
   read-back contradicts the plan. A separate issue (`RequiresReplace` or a
   plan-time refusal is that issue's decision). Under decision 1 it is not a
   routed attribute: `space_id` alone → no write; `space_id` + source → the
   source route; `space_id` + another attribute → the general PUT. No test
   or text claims any of these works.

Ruled out:

- **Fix the wrapper, keep two writes, read back after a failed second
  write.** Smallest diff, but a failed apply still leaves half a change and
  needs Write and Admin.
- **Always the general PUT, delete `SetStackSource`.** Least code, but a
  Write-role key loses the source-only change that the API and zenfra-docs
  allow it.
- **Retry a 403 through the other route.** Turns a permission refusal into a
  partial write by another door.
- **State from the write responses instead of GetStack.** The source route
  does not return the stack.
- **Prior state on every write error.** For an ambiguous write it would claim
  the old values while the API holds the new ones (decision 7).
- **Fix the API's base-field snapshot write or the client's retries here.**
  Different repositories or a different scope; decision 3 states the limit
  instead.

## Development Approach

- **testing approach**: TDD. Each task writes its failing tests first (the
  reproduction above shows the shape), then the fix, then green.
- complete each task fully before the next; tests cover success and failure;
  `make test` green before the next task
- every new file starts with the two `// ABOUTME:` lines
- never edit `.golangci.yml`

## Testing Strategy

- **unit**: client request shape on httptest (Task 1); resource routing,
  bodies, refusals and read-back on an httptest fake that binds the source
  route the way the API does (Task 2)
- **acceptance**: in-place source change and a combined change against a
  live control plane (Task 3); compiled and skipped under `make test`
- no e2e suite in this repository

## Progress Tracking

- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix
- keep this plan in sync with the work

## Implementation Steps

### Task 1: Client: the source route gets `{"source": ...}`

**Files:**
- Modify: `internal/zenfraclient/types.go`
- Modify: `internal/zenfraclient/stacks.go`
- Modify: `internal/zenfraclient/client_test.go`

- [x] test first (httptest, table raw_git and vcs): `SetStackSource` makes
      exactly one request, `PUT /api/v1/stacks/stack-1/source`, whose body's
      top-level keys are exactly `["source"]` and whose `source` decodes to
      the input (vcs: provider, integration_id, repository_id, ref, path) —
      fails on main
- [x] test: a 400 `{"error":"invalid_source",...}` comes back as an error
      with that code; one request (400 is not retried)
- [x] `types.go`: ``SetStackSourceRequest{Source StackSource `json:"source"`}``,
      with a comment naming the API's `SetSourceRequest`
- [x] `stacks.go`: `SetStackSource` sends `SetStackSourceRequest{Source: source}`;
      response body still ignored
- [x] `make test` green

### Task 2: Resource: one write per apply

**Files:**
- Modify: `internal/resource/stack/stack_resource.go`
- Modify: `internal/resource/stack/stack_labels_test.go`
- Create: `internal/resource/stack/stack_update_test.go`

- [x] harness (`stack_labels_test.go`): `fakeStackAPI` records the path of
      every write (a `paths []string` beside `writes`, so the labels tests
      stay as they are); serves `PUT /api/v1/stacks/stack-1/source` the way
      the API binds it (decode `{"source": ...}`; empty or unknown type →
      400 `invalid_source`; else store the source, answer
      `{"source": ...}`); the general PUT also applies `source` and `name`
      from the body; knobs: a status per route to refuse with, a GET
      failure (500, not retried) a test can switch off again, a malformed
      200 body on the general PUT after the change is saved
- [x] harness: `runUpdate` seeds `UpdateResponse.State` with the prior
      state, as the framework does; a sibling returns the response without
      failing on diagnostics, for the error-path tests
- [x] tests first, success (`stack_update_test.go`), each asserting the
      number of writes, their paths and body keys, and the state:
  - source only (raw_git ref `main`→`dev`): one write, the source route,
    keys `["source"]`; state ref `dev` — fails on main
  - source + name: one general PUT with `source` and `name`; no source-route
    write — fails on main
  - source + labels removed: one general PUT with `source` and `labels: []`
  - name only: one general PUT, no `source` key
  - source + `worker_pool_id` removed: the general PUT (route by semantic
    change, decisions 1 and 10); assert the route and the `source` key only
- [x] tests first, failure (each asserts the writes made and compares the
      resulting state with what the fake API holds at the end):
  - general PUT 403 on source + name: one write, no source-route write,
    error diagnostic carrying the Admin/Write sentence; the follow-up GET
    answers, so the state equals the API's (old source, old name)
  - source route 403 on source only: one write, no general PUT, error
    diagnostic; state equals the API's (old source)
  - general PUT answers 200 with a malformed body (the fake has saved the
    change): one write, error diagnostic that does not claim nothing was
    saved; the follow-up GET answers, so the state holds the NEW source
    and name (decision 7)
  - write refused and the follow-up GET fails too: the write diagnostic
    plus "state could not be refreshed, prior state kept"; state prior
  - write succeeds, GetStack fails, on each route: one write, "saved"
    diagnostic, state prior; a following `Read` (GET working again) returns
    the new source
  - no routed attribute changed (only `space_id` differs), GET works: zero
    writes, state from the API
  - no routed attribute changed, GET fails: zero writes, state prior, a read
    error that does not say anything was saved (decision 8)
- [x] `Update`: build the source (when changed), IaC and labels values and
      the `UpdateStackRequest` first, with all diagnostics checked (decision
      5); then dispatch per decision 1: other attribute changed →
      `UpdateStack` with `Source` set when it changed; source alone →
      `SetStackSource`; record whether a write completed; then the GetStack
      read-back; on a write error the one extra GetStack of decision 7 (state
      from it when it answers, the write error kept, its own mapping
      diagnostics checked before `State.Set`)
- [x] diagnostics per decisions 2 and 8 (`zenfraclient.IsForbidden` for the
      Admin/Write sentence, only on the general PUT that carried the source);
      a short comment at the dispatch says why it is one write and what that
      does not guarantee (decision 3)
- [x] `make test` and `make lint` green (`Update` already carries
      `//nolint:gocognit,gocyclo`; do not widen it)

### Task 3: Acceptance: in-place source change

**Files:**
- Modify: `internal/resource/stack/stack_resource_acc_test.go`

- [x] the config helper takes the source path (and the name), the existing
      callers keep `accSourcePath`
- [x] `TestAccStack_sourceInPlace`, steps: create with path `simple`;
      path → `longrun`: `plancheck.ExpectResourceAction(..., Update)`, id
      unchanged, `source.raw_git.path = longrun`; name + path → `simple`:
      Update, id unchanged, both changed; a final plan is empty
- [x] compiles and is skipped under `make test`; run under `make testacc`
      when a control plane is available and record the result for the PR
- ⚠️ `make testacc` not run: no control plane in this session (only
      `ZENFRA_API_TOKEN` is set; no `ZENFRA_API_ENDPOINT`, no
      `ZENFRA_ACC_SPACE_ID`). An open risk for the PR (Task 4)

### Task 4: Verify acceptance criteria

The unit fake copies the API's binding by hand, which is how this bug went
unseen. Two checks against the real API close that gap without a control
plane; the acceptance run covers the rest when one is available.

- [x] every behaviour in the Overview and decisions 1-8 has a test from
      Task 1 or 2
- ➕ [x] decision 5 had no test: `TestUpdate_DecodeErrorMakesNoWrite` (a
      source change with a labels value that does not decode makes no write;
      main makes the source write first)
- ➕ [x] the Task 1 vcs case uses ObjectID-shaped IDs, so the exact body it
      captures also binds in the contract check
- [x] the two reproduction cases (source only; source + name) fail on main
      and pass on the branch
- [x] contract check against the real API types, as a scratch test loaded
      with `go test -overlay` in `../zenfra-cloud/zenfra-api` (nothing
      written in zenfra-cloud, the scratch file deleted after): the exact
      bodies the provider's Task 1 and Task 2 tests capture (source route;
      general PUT with source and name) bind through gin into
      `service.SetSourceRequest` and `handler.UpdateStackRequest`, and the
      source passes `Validate`; the bare body still fails. Record the result
      for the PR
- [x] `make fmt`, `make lint`, `make test`, `make build` green
- [x] `make testacc` against a control plane when one is reachable
      (`ZENFRA_API_ENDPOINT`, `ZENFRA_API_TOKEN`, `ZENFRA_ACC_SPACE_ID`);
      otherwise "not run: no control plane" written down for the PR as an
      open risk, with the contract check above as what was verified instead

Results (2026-12-18, for the PR):

- Coverage: decision 1 routes: `SourceAloneGoesToTheSourceRoute`,
  `SourceAndNameGoToOneGeneralPUT`, `SourceAndLabelsRemovedGoToOneGeneralPUT`,
  `NameAloneSendsNoSource`, `SourceAndWorkerPoolRemovalGoToTheGeneralPUT`,
  `NoRoutedChangeMakesNoWrite`; decision 2: `GeneralPUTRefusedWithSourceNamesTheRoles`,
  `SourceRouteRefusedHasNoRoleSentence` (one write each, no other route);
  decision 4: the body keys asserted in the route tests; decision 5:
  `DecodeErrorMakesNoWrite`; decision 6: every success test reads the
  state back from GET; decision 7: `MalformedSuccessRecordsWhatTheAPISaved`,
  the two refusal tests, `RefusedAndRefreshFailedKeepsThePriorState`;
  decision 8: `SavedButReadBackFailedKeepsThePriorState` (both routes),
  `NoRoutedChangeAndReadFailedClaimsNoSave`. Decision 3 is a limit, stated
  in the dispatch comment and the PR, with no behaviour to test. The client
  wrapper: `TestSetStackSource_WrapsTheSource`,
  `TestSetStackSource_InvalidSourceIsAValidationError`.
- On main (6328ac6 extracted to a scratch directory, the branch's tests
  copied in): `TestUpdate_SourceAloneGoesToTheSourceRoute` and
  `TestUpdate_SourceAndNameGoToOneGeneralPUT` fail with
  `400 invalid source type: must be raw_git or vcs` from the source route;
  `TestSetStackSource_WrapsTheSource` fails on the bare body keys;
  `TestUpdate_DecodeErrorMakesNoWrite` fails with one source-route write.
  All pass on the branch.
- Contract check, zenfra-cloud main 599d13ec: the bodies captured by an
  overlay run of the provider's tests, read from a file by a scratch test
  in `zenfra-api/internal/handler` (overlay, nothing written in
  zenfra-cloud). Task 1 raw_git and vcs, Task 2 source only: bind into
  `service.SetSourceRequest`, `Validate` passes. Task 2 source + name: binds
  through `bindStackBody` into `handler.UpdateStackRequest`, name and source
  set, `Validate` passes. main's bare body binds an empty source and
  `Validate` fails with `invalid source type: must be raw_git or vcs`.
- ⚠️ `make testacc`: not run, no control plane (see Task 3). Open risk; the
  contract check above is what was verified instead.

### Task 5: [Final] Documentation

No zenfra-docs change, for the reasons in decision 9. The registry page is
the customer documentation for this change and ships in this PR.

**Files:**
- Modify: `internal/resource/stack/stack_resource.go` (the `source`
  description, decision 9)
- Modify: `docs/resources/stack.md` (generated)
- Modify: `CLAUDE.md`

- [x] `source` description per decision 9; `make docs`; the generated page
      reads correctly and nothing else in `docs/` changed
- [x] `CLAUDE.md` resources table, `zenfra_stack` row: an update is one
      logical mutation, source alone → `PUT /stacks/{id}/source`
      (`{"source": ...}`), otherwise one general PUT carrying `source` only
      when it changed
- [x] `git mv` this plan to `docs/plans/completed/`

### Task 6: Pull request

- [x] title and body per the writing-pr-descriptions skill; `Closes #<n>`
      once the issue exists (until then the body names the bug)
- [x] `Customer docs:` the regenerated registry page
      `docs/resources/stack.md` ships in this PR; no zenfra-docs change, with
      the decision 9 reason (never an unqualified `none`)
- [x] rollout: none; the API is unchanged and live. Customers get the fix
      with the next provider release
- [x] the contract-check and `make testacc` results from Task 4; when the
      acceptance test did not run, say so as an open risk
- [x] the guarantee as decision 3 states it, no stronger

## Post-Completion

*Items requiring manual intervention or external systems - no checkboxes, informational only*

- A provider release tag (see #18) puts the fix in customers' hands.
- File the `worker_pool_id` removal bug (decision 10) and the `space_id`
  change bug (decision 11) as their own issues.
- `make testacc` against a live control plane if Task 4 could not run it.
