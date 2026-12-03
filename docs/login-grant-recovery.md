# Login Grant recovery version 1

[ADR 0001](adr/0001-recover-interrupted-login-grant-refresh.md) defines the accepted scope. Use the same trusted relay origin and HTTPS configuration as ordinary native authorization. A Portal Session, account identifier, and Device Identity are never inputs.

## Capability

`GET /oauth/token` returns HTTP 200, `Cache-Control: no-store` and JSON `{"login_grant_recovery":1}` when the service supports version 1. Probe with no credentials. Older relays may return an unrelated response or a method or path error. Only the exact affirmative capability selects this protocol. In-memory reuse of a positive result is scoped to one configured origin and is valid only until service support becomes uncertain or the configuration changes. On suspected downgrade, refresh capability without credentials. In particular, an older response or a failed probe cannot authorize downgrading an already prepared exchange to a legacy credential submission.

## Prepare and redeem

Keep a random 32-byte recovery secret per Login Grant, independent of its tokens and other grants. Create a random 32-byte exchange ID per new operation even when the grant secret already exists. Wire encoding for both values is canonical unpadded base64url. Persist the exchange ID and recovery secret in the protected local record alongside the source and its sign-in parameters or refresh credential before sending anything. Durably replace the predecessor with the returned refresh token before using it for a later refresh. A failed successor write leaves the prepared operation available after restart.

For a capable relay, POST the ordinary URL-encoded authorization-code or refresh form to `/oauth/token` with its usual required fields plus:

| Field | Value |
| --- | --- |
| `recovery_exchange_id` | Encoded exchange ID |
| `recovery_secret` | Encoded per-grant secret |

A supporting installation creates an enrollment during code redemption, or during the first ordinary refresh of a legacy grant. Enrollment, the successor and the returnable recovery record commit together. The ordinary form remains unchanged for a legacy client or an older relay. A request using a new exchange on an enrolled grant must prove knowledge of its existing secret. An exact duplicate whose original rotation committed can receive HTTP 409 with `{"error":"recovery_required"}` and must continue through the recovery form.

## Resume an interrupted response

If the client cannot tell whether an initial exchange committed, or cannot save its successor durably, send the following URL-encoded form to the same endpoint. The proof uses HMAC-SHA256 with the 32 decoded recovery secret bytes as the key. Its message is the UTF-8 string `clipp-login-grant-recovery-v1:` concatenated with the canonical encoded exchange ID. Encode the 32-byte result as unpadded base64url.

| Field | Value |
| --- | --- |
| `grant_type` | `clipp_recover_login_grant` |
| `client_id` | The original registered public client |
| `recovery_exchange_id` | The prepared exchange ID |
| `recovery_proof` | The exchange-scoped proof |

- HTTP 200 returns the standard OAuth token fields with the **same successor refresh token**. Recovery keeps the current Login Grant and refresh generation. If the original access token has expired, recovery can issue another on the same grant under the existing access lifetime. Repeating a lost recovery response is safe.
- HTTP 404 with `{"error":"exchange_not_found"}` means the requested exchange is not currently visible as committed. Retry only the exact prepared original request, with the same original fields, secret and exchange ID. A commit can become visible just after the 404. The exact retry checks under the existing account and grant locks and returns `recovery_required` if the original wins that race. A generic 404 does not permit resubmission.
- HTTP 401 is a definitive refusal under the current grant and account rules. Proof for a different exchange, grant or client cannot authorize recovery. Unlike an unproven submission of a consumed refresh credential, a standalone failed recovery request cannot revoke a grant.
- A timeout, unreachable relay, HTTP 429 or HTTP 503 leaves the outcome unresolved. Retain the pending exchange and retry recovery. An unrecognized response, including an old relay's response to a recovery form, cannot authorize sending the predecessor in a legacy form.

The latest recoverable exchange is bound to the current successor generation. A later rotation supersedes the previous returnable result. The opaque exchange ID remains attached to its existing refresh history record, without the outcome or any verifier, until the normal grant history is removed. A known superseded exchange is refused. An initial refresh with the enrolled grant secret and an already consumed credential is also refused if its source or exchange differs. An unproven bearer replay retains the existing revocation behavior. Revocation removes the returnable result and prevents new access, and existing grant/account generation checks and idle and absolute expiry govern recovery. Recovery does not extend any Login Grant deadline. The relay stores a verifier for the per-grant secret and one bounded result containing encrypted tokens per active grant. The recovery proof derives the result encryption key and is itself verified by digest. Neither token bodies nor recovery secrets are stored in cleartext by this protocol. The normal consumed-generation history and strict replay revocation still apply to an old credential without recovery proof.
