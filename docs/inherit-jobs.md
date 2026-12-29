# Inherit jobs and the inherit vault: API contract

This is the contract between the backend and the Toolbox frontend for uploading game data with a transfer code (引继码). It replaces `POST /api/inherit/{server}/{upload_type}/submit`, which now answers `410`. Delete this document once the frontend has shipped; after that the code and its comments are the reference.

## 1. Why the flow changed

Project SEKAI JP (and EN, expected to follow) changed transfer codes. A code is valid for 24 hours after it is generated and works once. A second executing call returns a bare `403` with no body. After another device executes the transfer, the device that generated the code can no longer log in. The old route executed the transfer, fetched the data and dropped the session, so the owner was left without a way back into the account.

The new flow:

- requires a Toolbox login;
- shows the account before anything is used up, and waits for the owner to confirm;
- stores the game login credential in an encrypted vault (7 days), right after the transfer and before anything else;
- issues a new transfer code right after login and before fetching data, and shows it to the owner;
- lets the owner see that code again, or issue another one from the stored credential, from the vault.

## 2. Conventions

- **Authentication.** Every endpoint below needs the Kratos session cookie (the browser sends it; Oathkeeper checks it). Without one: `401`.
- **Envelope.** Responses use the usual envelope:

  ```json
  {"status": 200, "message": "ok", "updatedData": { ... }}
  ```

  Errors carry a stable machine code in `updatedData.code` and a Chinese message for display in `message`:

  ```json
  {"status": 400, "message": "引继码格式不正确（应为 16 位字母或数字）", "updatedData": {"code": "inherit_id_invalid"}}
  ```

  Branch on `code`, never on `message`.
- **Ownership.** A job or vault entry that belongs to someone else is reported exactly like one that does not exist (`404`).
- **Times** are RFC 3339 UTC strings.
- **Game user IDs** are only ever shown masked (`16*************363`).

## 3. Steps

A job goes through these steps in order. Every step is listed in every snapshot from the start, with a status.

| Step | What happens | Can it consume the code? |
| --- | --- | --- |
| `bootstrap` | Signed cookies (JP) and current app version | no |
| `preview_captcha` | Obtain a JP WAF token before the checking call; `skipped` when a fresh token is cached or the server is not gated | no |
| `preview` | Non-executing inherit call (`isExecuteInherit=False`): nickname, rank, masked game user ID, transfer restriction | no |
| `awaiting_confirm` | The job pauses until the owner confirms (5 minutes at most) | no |
| `execute_captcha` | Obtain a fresh JP WAF token before the executing call; `skipped` when one is already cached or the server is not gated | no |
| `execute` | Executing inherit call; the game hands back the account credential | **yes**, from here on |
| `vault_store_credential` | The credential is sealed and committed to the vault before any further network call | |
| `login` | Login with the credential | |
| `issue_new_code` | New transfer code (retried 3 times) | |
| `vault_store_code` | The new code is sealed into the same vault entry | |
| `fetch_suite` | Suite data, with the client's usual follow-up calls | |
| `fetch_mysekai` | MySekai data (only for `upload_type: mysekai`, else `skipped`) | |
| `upload` | Data is stored like any inherit upload | |
| `done` | Finished successfully | |

Step status: `pending`, `running`, `done`, `failed`, `skipped`. A step may list sub-steps (one per group of game requests; a sub-step reported twice updates its entry) with status `running`, `done`, `warning` (a non-critical call failed, the step goes on) or `failed`:

| Step | Sub-steps |
| --- | --- |
| `bootstrap` | `cookies` (JP only), `version` |
| `preview_captcha`, `execute_captcha` | `auto_1`, `auto_2`, `auto_3` for attempted automatic solves (only those actually attempted) |
| `preview` | `inherit_check` |
| `execute` | `inherit_execute` |
| `login` | `auth` |
| `issue_new_code` | `issue_code` (the same entry is updated on each of the up to 3 attempts) |
| `fetch_suite` | `suite`, `suite_followup`, `home_refresh`, `home_refresh_final` |
| `fetch_mysekai` | `maintenance_check`, `mysekai`, `mysekai_followup` |

`version_refresh` can appear under `preview`, `login`, `issue_new_code`, `fetch_suite` or `fetch_mysekai` when the game answered `426` (the data or asset version Toolbox sent is behind the game's). The backend then looks for newer versions (the version file, then a fresh login once logged in, then the 426 answer) and retries that one call. The note names the source and the versions (`login data=… asset=…`), or `unchanged` / `error` when nothing newer was found. The executing call (`inherit_execute`) is never retried.

Job status: `running`, `awaiting_confirm`, `solving_captcha`, `awaiting_captcha`, `succeeded`, `failed`, `cancelled`. `solving_captcha` means the automatic solver is trying; `awaiting_captcha` means the owner must complete the manual fallback (§10). The `preview_captcha` or `execute_captcha` step and its `auto_N` sub-steps are included in job WebSocket `event` messages and snapshots. For example, an attempt starts with `event: {"step":"preview_captcha","substep":"auto_1","status":"running"}` and ends with `done` or `failed`.

## 4. Job endpoints

### 4.1 Create a job

`POST /api/inherit/jobs`

```json
{
  "server": "jp",
  "upload_type": "suite",
  "inherit_id": "ABCDEFGH12345678",
  "inherit_password": "the code's password",
  "new_password_mode": "reuse"
}
```

| Field | Rule |
| --- | --- |
| `server` | `jp` or `en` |
| `upload_type` | `suite` or `mysekai`. `mysekai` needs a verified QQ binding |
| `inherit_id` | 16 letters or digits (surrounding spaces are trimmed) |
| `inherit_password` | required, at most 64 bytes; not trimmed |
| `new_password_mode` | `reuse`: the new code gets the password just entered, which must then be 8–16 printable ASCII characters without spaces. `random`: 12 random characters from `[A-Za-z0-9]` |

Everything above is checked before the game server is contacted.

`202`:

```json
{"status": 202, "message": "job created", "updatedData": {"job_id": "…uuid…", "job": { /* snapshot, §4.2 */ }}}
```

Errors: `invalid_request`, `invalid_server`, `invalid_upload_type`, `inherit_id_invalid`, `inherit_password_invalid`, `new_password_mode_invalid`, `reuse_password_invalid` (400); `mysekai_requires_qq` (403); `job_already_running` (409, one active job per user; see below); `rate_limited` (429, 10 jobs per user per hour); `server_busy` (429, `Retry-After`); `game_degraded` (503, `Retry-After`); `vault_unavailable`, `identity_unavailable`, `store_unavailable` (503).

`job_already_running` also carries the ID of the caller's own running job, so a page that lost it (reload, another tab) can reattach with §4.2 and the WebSocket instead of waiting for the job to end. The ID is only ever the caller's own job; when the backend cannot name it, `job_id` is absent.

```json
{"status": 409, "message": "你已有一个进行中的引继任务", "updatedData": {"code": "job_already_running", "job_id": "…uuid…"}}
```

### 4.2 Snapshot

`GET /api/inherit/jobs/{job_id}` returns the job (`200`). The record lives for one hour after creation.

```json
{
  "id": "…",
  "server": "jp",
  "upload_type": "suite",
  "new_password_mode": "reuse",
  "status": "awaiting_confirm",
  "current_step": "awaiting_confirm",
  "code_state": "unused",
  "steps": [
    {"name": "bootstrap", "status": "done", "started_at": "…", "finished_at": "…",
     "substeps": [{"name": "cookies", "status": "done", "at": "…"}, {"name": "version", "status": "done", "at": "…"}]},
    {"name": "preview", "status": "done", "started_at": "…", "finished_at": "…", "substeps": [ … ]},
    {"name": "awaiting_confirm", "status": "running", "started_at": "…"},
    {"name": "execute", "status": "pending"}
  ],
  "preview": {
    "nickname": "Miku",
    "rank": 150,
    "game_user_id_masked": "16*************363",
    "transfer_restriction": {
      "is_restrict_device_transfer": false,
      "restrict_end_at": 0,
      "rest_transfer_count": 0,
      "is_world_bloom_chapter": false,
      "restrict_rank": 0,
      "game_character_id": 0
    }
  },
  "unlock": {"kind": "password", "initialized": false},
  "confirm_deadline": "…",
  "error": {"code": "…", "message": "…"},
  "warnings": [{"code": "…", "message": "…"}],
  "vault_entry_id": "…",
  "new_code": {"inherit_id": "NEWCODE987654321", "password": "…", "expires_at": "…"},
  "created_at": "…",
  "updated_at": "…",
  "finished_at": "…"
}
```

- `code_state` says what is known about the transfer code the owner entered: `unused` (no transfer was executed, the code still works), `unknown` (the executing call was sent and nobody knows whether the game carried it out), `used` (the game executed the transfer), `rejected` (the game does not accept the code). It is the only field to derive "is my code still valid?" from; step statuses and error codes are not (a step that was never reached is `skipped`, also when the job failed before `execute`). It is absent for jobs created by an older backend: show nothing about the code then. The backend saves `unknown` before it sends the executing call, so the value is right even when the process is killed.
- `transfer_restriction` mirrors the game's `UserRestrictInfo`; `restrict_end_at` is in epoch milliseconds. It is absent when the game sends none. If `is_restrict_device_transfer` is true and `rest_transfer_count` is 0, the job fails with `transfer_restricted` instead of waiting.
- `unlock` says what the confirm step needs (§6): `kind` is `password` (the Toolbox password) or `pin` (a vault PIN). `initialized: false` means the owner's vault key does not exist yet and the confirm input creates it. The value is the one from the creation of the job until the confirmation is accepted; from then on it describes the key which that confirmation created, moved to a PIN (§6.1) or opened. It does not follow a move or a vault reset made elsewhere, `GET /api/inherit/vault/key` (§5.1) does.
- `new_code` appears as soon as `issue_new_code` succeeded and stays for the life of the job record (one hour), **whatever happens afterwards**: a later failure still shows it. After that, the code is only available from the vault (§5).
- `error` is set when the status is `failed` or `cancelled`; `warnings` lists problems that did not stop the job (§7).
- `vault_entry_id` appears once the credential is stored.

### 4.3 Confirm

`POST /api/inherit/jobs/{job_id}/confirm`, only while `status` is `awaiting_confirm`:

```json
{"password": "toolbox password"}
```

or, for `unlock.kind: pin`, `{"vault_pin": "…"}`. See §6 for `previous_password` and for choosing a PIN when `unlock.kind` is `password`. `202` with the snapshot. The job then executes the transfer.

Errors: `job_not_found` (404); `job_not_awaiting_confirm` (409); `job_hosted_by_another_replica` (409, retry confirmation on the replica running the job); every unlock error of §6.

### 4.4 Cancel

`POST /api/inherit/jobs/{job_id}/cancel`, allowed until the owner confirms, and after that only while the job is in `solving_captcha` or `awaiting_captcha` (the executing call has not been sent yet). Nothing has been executed, so the code stays valid. `200` with the snapshot; the job ends as `cancelled` / `cancelled`. After confirmation otherwise: `409 cannot_cancel`.

### 4.5 WebSocket

1. `POST /api/inherit/jobs/{job_id}/ws-ticket` → `{"ticket": "…", "expires_in": 30}`. The ticket works once, for this job and this user, within 30 seconds.
2. Open `wss://<api host>/api/inherit/jobs/{job_id}/ws?ticket=<ticket>` (the session cookie is sent as usual). A bad or used ticket gets `401 ws_ticket_invalid` before the upgrade.

Server to client (JSON text frames):

| `type` | Fields | When |
| --- | --- | --- |
| `snapshot` | `job` | Right after connecting |
| `event` | `event`, `job` | Every step or sub-step transition, and every change of the job record. `job` is the full new snapshot; `event` is `{"step", "substep"?, "status", "note"?, "error_code"?, "at"}` |
| `ack` | `action` (`confirm` / `cancel`), `job` | The command was accepted |
| `error` | `action`, `code`, `message` | The command was refused (same codes as the HTTP endpoints) |
| `ping` | `at` | Every 15 seconds |

The server also sends WebSocket ping control frames every 15 seconds (browsers answer them by themselves) and closes the socket when nothing has arrived for 60 seconds. When the job ends, the last `event` carries the final snapshot and the server closes with code 1000. A job that is already finished gets one `snapshot` and a close.

An unfinished job keeps its shared lease across backend replicas. A replica can report the shared job state while the lease and the job's heartbeat are live. The runner verifies the lease before consuming or issuing an inheritance code. If Redis cannot check the lease after consumption and neither vault store saved the credential, the runner can recover a replacement code while still holding the owner lock. A recovery result that neither store takes is available on the running replica until the job expires; meanwhile the replica keeps trying to store it (§7.1). A WebSocket connected to another replica sends one snapshot. Live updates and confirmation are served by the replica running the job.

Client to server:

```json
{"type": "confirm", "password": "…"}
{"type": "confirm", "vault_pin": "…"}
{"type": "confirm", "password": "…", "previous_password": "…"}
{"type": "confirm", "previous_password": "…", "vault_pin": "…"}
{"type": "confirm", "password": "…", "vault_pin": "…", "create_key": true}
{"type": "confirm", "vault_pin": "…", "create_key": true}
{"type": "cancel"}
{"type": "pong"}
```

If the socket drops, fetch a new ticket and reconnect; the first `snapshot` brings the client up to date. `GET` (§4.2) works as a polling fallback.

## 5. Vault endpoints

A vault entry is one transferred account: its login credential (kept 7 days from the transfer) and the latest transfer code issued for it (24 hours from issue). Both are encrypted to the owner's key (§8).

### 5.1 Key status

`GET /api/inherit/vault/key`:

```json
{"initialized": true, "kind": "password", "key_version": 1793375683278469, "created_at": "…", "updated_at": "…"}
{"initialized": false, "kind": "pin", "identity_has_password": false}
```

`key_version` identifies the key pair. It is an opaque, increasing integer (below 2^53) that changes on every reset; entries sealed to an earlier version answer `entry_stale`.

### 5.2 List entries

`GET /api/inherit/vault/entries` → `200` with an array, newest first (metadata only):

```json
[{
  "id": "…",
  "server": "jp",
  "game_user_id_masked": "16*************363",
  "job_id": "…",
  "created_at": "…",
  "credential_expires_at": "…",
  "has_code": true,
  "code_issued_at": "…",
  "code_expires_at": "…",
  "readable": true,
  "pending": false
}]
```

`has_code` is false once the code is older than 24 hours (or none was issued). `readable` is false for entries sealed to a key that was reset. `pending` is true while the entry is temporarily parked in Redis because PostgreSQL was unavailable; it still opens normally.

### 5.3 Reveal the current code

`POST /api/inherit/vault/entries/{entry_id}/reveal` with the unlock body (§6) → `{"inherit_id", "password", "code_expires_at"}`.

Errors: `entry_not_found` (404), `code_not_available` (404: no code or older than 24 hours; re-issue instead), `entry_stale` (410), unlock errors.

### 5.4 Issue a new code

`POST /api/inherit/vault/entries/{entry_id}/reissue`:

```json
{"password": "toolbox password", "new_password_mode": "random"}
```

The backend logs in with the stored credential and issues a new code, which replaces the stored one; the game invalidates the previous code. This takes a few seconds. `200`:

```json
{"inherit_id": "…", "password": "…", "code_expires_at": "…", "warnings": [{"code": "vault_store_failed", "message": "…"}]}
```

`reuse` reuses the password of the stored code; without one: `409 no_previous_password`. If the new code could not be stored, it is still returned once, with a `vault_store_failed` or `vault_db_unavailable` warning: show it prominently.

Errors: `entry_not_found`, `entry_stale`, `no_previous_password`, `game_degraded`, `server_busy`, `reissue_login_failed` (502: the stored credential no longer works), `reissue_rejected`, `reissue_failed` (502), unlock errors.

Reissue, entry destruction, vault reset, and permanent account deletion are serialized per owner. Reissue requires an active account and a live entry. An unavailable vault returns `503 vault_unavailable` before reissue starts. The same answer to an unlock means that the server cannot open the owner's key whatever the secret is; it does not count as an attempt, and resetting the vault would only destroy what it holds. A storage failure while reserving the owner's vault returns `503 store_unavailable`.

### 5.5 Destroy an entry ("我已恢复")

`DELETE /api/inherit/vault/entries/{entry_id}` → `200`. The entry becomes unreadable at once and is deleted shortly after. The vault records the destruction in PostgreSQL to prevent a pending Redis record from restoring the entry. A retry can finish Redis cleanup while that record is retained. No unlock needed.

### 5.6 Reset the vault

`POST /api/inherit/vault/key/reset`:

```json
{"password": "toolbox password", "confirm": true}
```

Discards the key pair and **destroys every entry**. Identities without a Toolbox password send only `{"confirm": true}`. `200` → `{"destroyed_entries": 2}`. Errors: `reset_confirmation_required` (400), `password_invalid`, `unlock_rate_limited` (§6, Attempts).

## 6. Unlock (step-up)

Confirming a job, revealing and re-issuing all carry the owner's secret in the body. It is checked on every request; there is no "recently re-authenticated" window, because the same input is what decrypts the owner's key.

| `unlock.kind` | Send | Checked by |
| --- | --- | --- |
| `password` | `password`: the Toolbox password | Kratos (a real password login) |
| `pin` | `vault_pin`: 8–128 characters | opening the key |

- **First use.** The first job confirmation creates the key pair from the same input: the password for identities that have one, otherwise a new vault PIN the owner chooses then. An owner with a password can choose a PIN as well (§6.1). Ask for the PIN twice in the UI; it cannot be recovered.
- **Identities without a password.** Toolbox accounts created through Google or Apple sign-in, or with a passkey only, have no Toolbox password; they use a vault PIN. Such an account that later adds a password keeps its PIN for the vault. An owner whose password is gone but whose key is still password based opens it with `previous_password` and a new `vault_pin` (§6.1), or resets the vault without a password.
- **Password changed.** Toolbox passwords are changed in the Kratos settings page, which the backend never sees. After a change, the new password passes Kratos but does not open the key: the request fails with `409 vault_password_changed`. Ask for the previous password once and repeat the request with both:

  ```json
  {"password": "new password", "previous_password": "old password"}
  ```

  The key is then protected by the new password from that request on.
- **Password reset (forgotten password).** After a reset through account recovery the previous password is unknown, so the stored entries cannot be opened any more. The same `vault_password_changed` answer appears; the only way forward is the vault reset (§5.6), which destroys the entries. The message says so; show the reset as the second option of that dialog. A forgotten vault PIN works the same way.
- **Attempts.** At most 10 unlock attempts per user per 15 minutes; then `429 unlock_rate_limited`. A success clears the count. Wrong passwords, old passwords and PINs share the count. The password of a vault reset (§5.6) is part of it too, and is also counted on its own with the same limit; an unlock does not clear that second count. A second unlock while one is still running gets the same answer.

Unlock errors: `password_required`, `vault_pin_required`, `vault_pin_invalid_format` (400); `password_invalid`, `vault_pin_invalid`, `previous_password_invalid` (403); `vault_password_changed`, `vault_not_initialized` (409); `unlock_rate_limited` (429); `identity_unavailable`, `vault_unavailable`, `store_unavailable` (503).

### 6.1 A PIN instead of the password

The vault is moving from the Toolbox password to a PIN of its own. A request moves a key to a PIN by sending `previous_password` and `vault_pin` and **no `password`**; it creates a PIN based key with `create_key`. Moving a key works wherever the unlock body goes: confirm, reveal and re-issue. Creating one works in the confirm, like every first use. The confirm takes the same fields over HTTP (§4.3) and over the WebSocket (§4.5).

| Key (§5.1) | Send | Result |
| --- | --- | --- |
| `initialized: false`, identity with a password | `password`, `vault_pin`, `"create_key": true` | The current password is checked like in every other unlock, then a PIN based key is created |
| `initialized: false`, identity with a password | `vault_pin`, `"create_key": true` | `400 password_required`: ask for the current password as well; nothing is created |
| `initialized: false`, identity without a password | `vault_pin`, `"create_key": true` | A PIN based key is created |
| `initialized: false` | `vault_pin` | Identities with a password: `400 password_required`, nothing is created. Without one: a PIN based key is created, as before |
| `kind: password` | `previous_password`, `vault_pin` | The key is opened with the old password and protected by the PIN from then on |
| `kind: password` | `vault_pin` | `400 password_required`: ask for the old password as well |
| `kind: pin` | `vault_pin` | The key is opened; a `previous_password` is ignored |

- Send `create_key` only with a PIN that the owner has just typed twice. It is ignored when there is a key already, so the request can be repeated.
- `identity_has_password` (§5.1) says whether the password is needed. A session alone never decides what opens the vault of an owner who has a password. While Kratos cannot tell, the answer is `503 identity_unavailable` and nothing is created.
- A wrong password there gets `403 password_invalid` and counts as an attempt. A PIN of the wrong length is refused before the password is checked.
- `password_required` in answer to a `vault_pin` means that the page is out of date: the key is password based, or it was reset meanwhile. Load `GET /api/inherit/vault/key` again and ask for what the table says.
- `previous_password` is the password the vault was last protected with: the Toolbox password, or the one from before if it was changed and the vault was never carried over. Opening the key is the only check; the current password is not asked for. A wrong one gets `403 previous_password_invalid`.
- The key changes in the unlock step. It is PIN based from then on, even if the same request fails afterwards for another reason (`code_not_available`, `game_degraded`, …). Entries stay readable and `key_version` stays the same. There is no way back to the password except a reset (§5.6).
- When the answer was lost or was a `5xx`, the same unlock body can be sent again: a key that is already PIN based opens with `vault_pin`.
- When two tabs choose different PINs, the first one counts. The other gets `403 vault_pin_invalid` (`429 unlock_rate_limited` while the first request is still running). A tab that still sends only `password` gets `400 vault_pin_required`.
- An owner who does not know the old password any more has to reset the vault.
- With a `password` and no `create_key` in the body nothing changes: the request means what it meant before, and the `vault_pin` of a password based key is ignored. A later release will stop accepting passwords.

## 7. Job error and warning codes

`job.error.code` (the job stopped):

| Code | Meaning | Code still valid? |
| --- | --- | --- |
| `inherit_invalid` | 继承码无效、已使用或已过期 (the game answered 403) | — |
| `inherit_restricted` | The game refuses transfers for this account (405) | yes |
| `transfer_restricted` | No transfers left during the current event | yes |
| `confirm_timeout` | Not confirmed within 5 minutes | yes |
| `cancelled` | Cancelled by the owner | yes |
| `game_degraded`, `server_busy` | Refused before executing | yes |
| `captcha_required` | The game's WAF asked for a CAPTCHA (405 with `x-amzn-waf-action: captcha`) and none was solved: the owner did not pass it within 5 minutes, the token ran out before the call, or no captcha service is configured. The code was not used; start again and complete the CAPTCHA (§10) | yes |
| `game_maintenance`, `game_unavailable`, `game_error` | Before `execute`: nothing used. During fetch: see below | |
| `game_version_outdated` | The game answered `426`: it has newer data than Toolbox knows, and a refresh found nothing newer yet (Toolbox has not caught up with a game update). Not a problem with the code. Ask the owner to try again later | before `execute` (including a `426` on the executing call itself): yes; after: no. The new code, if one was issued, is in the snapshot, and in the vault unless a `vault_store_failed` warning says otherwise |
| `execute_uncertain` | The executing call failed without a definite answer (a timeout, a 5xx, an unexpected status, an unreadable answer), or the backend stopped while it was running: the code may have been used. Tell the owner not to retry it elsewhere and to check the vault. With `code_state: used` the transfer certainly happened and only the credential is in doubt | see `code_state` |
| `credential_lost` | The transfer was executed, but the credential could be stored neither in PostgreSQL nor in Redis for five minutes, and no new code was issued | no |
| `store_unavailable` | The job state could not be saved right before the executing call, so the call was not made | yes |
| `login_failed` | The credential is in the vault but login failed. Offer re-issue from the vault | no |
| `fetch_failed`, `mysekai_unavailable` | Data could not be fetched. The new code (if issued) is in the snapshot and the vault | no |
| `mysekai_photo_missing` | The account has no MySekai photo, and the upload needs one: the photo mission of the MySekai beginner missions is not done. Ask the owner to log in with the new code, finish the mission and start again with a fresh code; another attempt before that fails the same way and uses up another code | no |
| `upload_failed`, `upload_forbidden` | The data could not be stored (`upload_forbidden`: the account is bound to another Toolbox user) | no |
| `job_interrupted` | The job was cut off (usually a backend restart) in a state that is known. `code_state: unused`: nothing was executed. `code_state: used`: the account is safe, either `new_code` is present or the `issue_code_failed` warning asks the owner to re-issue from the vault (§7.1) | see `code_state` |
| `internal_error` | | |

`job.warnings[].code` (the job went on):

| Code | Meaning | What to show |
| --- | --- | --- |
| `issue_code_failed` | No new code was issued; the credential is in the vault | Ask the owner to re-issue from the vault now: it is their only way back into the account |
| `vault_db_unavailable` | PostgreSQL was down; the sealed credential is parked in Redis and moved over later | Informational |
| `vault_store_failed` | The credential (or the new code) could not be stored at all | Insist that the owner writes down `new_code` now |
| `game_version_outdated` | Accompanies `login_failed` or `issue_code_failed` when the cause was a `426` that a refresh could not cure | Say the game was just updated. Re-issuing from the vault later works only when the credential was stored (no `vault_store_failed` warning) |

### 7.1 A job and a backend restart

- From the stop signal on, no job crosses the executing call any more. Jobs that wait (for a confirmation or a captcha) end at once with `job_interrupted`, `code_state: unused`.
- A job past that point is allowed to finish; the backend exits only when it has ended (at most `backend.transfer_drain_timeout_seconds`, 150 by default). New requests are not accepted meanwhile, but an open WebSocket keeps receiving events.
- When neither PostgreSQL nor Redis takes the result, the new code exists only in the backend's memory. The job is already reported as finished, with a `vault_store_failed` warning, but the backend keeps trying to store the code (and the credential) and holds up a restart for the same time. Once the vault has them, the warning disappears and `vault_entry_id` appears on the finished job. If no store answers in time, the code is lost and the log names the job.
- When the process is killed anyway, the job's heartbeat (a Redis key with a 45-second life) expires. Snapshots then report the job as `failed`, and the owner can start another one, without waiting for the 15-minute lease. The backend looks the job up in the vault first: if the credential is there, the snapshot carries its `vault_entry_id` even though the job never recorded it.

## 8. Storage, retention and security

- **Encryption.** Each owner has an X25519 key pair. The private key is wrapped with a key derived from the owner's Toolbox password (or vault PIN) with Argon2id, then with a server master key. Vault records are sealed to the public key (ephemeral X25519, HKDF-SHA256, AES-256-GCM), bound to the entry ID, owner, server and key version. The database alone, the master key alone, or the owner's password alone cannot open a record. The format records `wrap_scheme` (see below for keys, `x25519-hkdf-sha256-aes256gcm-v1` for entries), the Argon2id parameters and the key and master-key versions, so any of them can change later.
- **The public key is checked before anything is sealed to it.** Opening the private key also computes its public key; when that is not the stored one, the vault answers `vault_unavailable`, counts no attempt and writes an error to the log. A job uses the key its owner confirmed with. If the owner replaced the key after confirming, the job needs the master key's word for the new one and otherwise ends with `store_unavailable`, `code_state: unused`.
- **Key wrap schemes and rollback.** In `x25519-argon2id-v1` the master key's layer is bound to the owner and the versions. In `x25519-argon2id-v2` it is bound to the public key as well, so the master key can vouch for it without the owner's secret. Release 9.10 opens both and writes `v1`; every later release writes `v2`: new keys use it and existing ones move to it when they are next opened, without a new password or PIN. 9.10 is therefore the oldest release to roll back to, because 9.9.x opens only `v1` and would lock owners out.
- **During a job** the confirm step uses only the public key; the private key is opened in memory for that request and dropped. The new code shown in the snapshot is kept, for the job record's hour, sealed under the master key alone and bound to the job and owner. This is the one place the server could read a code without the owner; it is limited to the newest code and one hour, and the 7-day credential is never stored that way.
- **Retention.** The credential is deleted 7 days after the transfer, the code 24 hours after it was issued, a destroyed entry within minutes. A reset deletes everything. The clean-up needs only the database: it also runs while the vault is unavailable because of its master key.
- **Audit and notices.** Job creation, confirmation and cancellation, credential storage, reveal, re-issue, destroy, key creation, key re-wrap and reset are recorded in the system log without secrets or full game user IDs. A reveal or re-issue also sends an email to a verified address, and so does a key that is created, moved to a PIN or reset. The change does not wait for the mail and stands if it cannot be sent.
- **Frontend.** Do not keep the transfer code or its password in `localStorage` (the old "remember" option did); the job only needs them in the create request.

## 9. The old endpoint

`POST /api/inherit/{server}/{upload_type}/submit` answers `410` for every server and type, with `updatedData.code: "client_update_required"` and a message telling the user to reload the page or update the client.

## 10. The AWS WAF CAPTCHA

Project SEKAI JP gates the two inherit calls (`POST /api/inherit/user/{id}`, the checking and the executing one) behind an AWS WAF CAPTCHA; the login, new-code and data calls that follow are not gated. The challenge must be solved **on the game's own domain** and its token is bound to the **address that solved it**. Both the automatic solver and the manual fallback run on the game's egress. EN has no CAPTCHA and never waits for one.

### 10.1 How a job gets its token

When an automatic solver is configured, the backend first asks it to solve the challenge. Each returned token is checked through the actual game egress with a made-up transfer code before it is cached. A solver error or a token rejected by the game WAF counts as one failed attempt; after three consecutive failures (or the automatic wait budget expires) the job switches to the manual **`inherit-captcha` service** (`cmd/inherit-captcha`, a nested module). That service streams the real challenge over a WebSocket and replays the owner's clicks (§10.2). The backend keeps the solved token in Redis (`inherit:waf-token:<server>`, 45 seconds by default) and sends it as `x-aws-waf-token` on the gated calls. A short Redis lock prevents replicas from asking the automatic solver for the same shared token at once.

Because the token is short-lived, a job asks for it **right before each gated call**, after the bootstrap and again after the confirmation:

- a cached token with at least 8 seconds left is used at once;
- otherwise the job enters `solving_captcha` while automatic attempts run. After three failures, or when no automatic solver is configured, it enters `awaiting_captcha` and waits up to 5 minutes for the owner's manual solve. It holds no concurrency slot or breaker admission while obtaining a token, and takes them again before the call. The owner can cancel during either wait, including after confirmation (§4.4);
- when the wait runs out the job fails with `captcha_required`; nothing was sent, the code is unused.

A gated call that the WAF refuses anyway fails the job with `captcha_required` and drops the refused token from the cache, so the next job asks for a fresh solve.

When `inherit_captcha_service_url` is empty nothing can solve the challenge: a JP job does not wait and its gated call fails with `captcha_required` at once. Startup validation requires the manual service when the automatic solver is configured.

### 10.2 The captcha socket

`GET /api/inherit/captcha/ws` (session cookie, WebSocket upgrade). It opens only for a user who owns a job in `awaiting_captcha`, one socket per user:

| Refusal | |
|---|---|
| `401 unauthenticated` | no session |
| `403` (`untrusted request origin`) | a page of another site opened it |
| `409 captcha_not_needed` | the user has no job waiting for a CAPTCHA (it may just have gone on) |
| `503 captcha_unavailable` | no captcha service is configured for the job's server |
| `429 websocket_limit` | the user already has a captcha socket |
| `426 websocket_required` | not an upgrade request |

Server to client, JSON text messages:

| `type` | fields | meaning |
|---|---|---|
| `frame` | `data` (base64 JPEG), `width`, `height` | the challenge as it looks now; draw it and map clicks to its pixels |
| `solved` | | solved; the token is cached and the job goes on within a second |
| `already_valid` | | a token is cached already (someone else solved it); the job goes on |
| `busy` | | another user is solving; connect again in a few seconds |
| `error` | `status` | the session ended due to inactivity (`idle_timeout`, `timeout`), a lost result (`verification_lost`), or a service error (`captcha_service_unreachable`, `challenge_load_failed`, `signature_failed`, `screencast_failed`, `probe_failed`) |

Client to server: `{"type":"click","x":N,"y":N}`, in frame pixels. The socket closes after `solved`, `already_valid`, `busy` and `error`, and without a message within 15 seconds after the session it was opened with ends.

The frontend opens the socket whenever its job is in `awaiting_captcha` and closes its dialog when the job leaves that status. The solved token is never sent to the browser: the service reports it to the backend in a `token` message that the proxy keeps.

The browser shows a passed verification after the backend confirms it cached the result. If delivery fails while the job is still waiting, the user can reopen the CAPTCHA on the same job.

See `cmd/inherit-captcha/README.md` for the service itself.
