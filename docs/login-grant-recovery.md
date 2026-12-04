# Login Grant recovery version 2

[ADR 0001](adr/0001-recover-interrupted-login-grant-refresh.md) defines the accepted scope. Use the same trusted relay origin and HTTPS configuration as ordinary native authorization. A Portal Session, account identifier, and Device Identity are never inputs.

## Capability

`GET /oauth/token` returns HTTP 200, `Cache-Control: no-store` and JSON `{"login_grant_recovery":2}` when the service supports version 2. Probe with no credentials. Older relays may return an unrelated response or a method or path error. Only the exact affirmative capability selects this protocol. In-memory reuse of a positive result is scoped to one configured origin and is valid only until service support becomes uncertain or the configuration changes. On suspected downgrade, refresh capability without credentials. In particular, an older response or a failed probe cannot authorize downgrading an already prepared exchange to a legacy credential submission.

## Prepare and redeem

Keep a random 32-byte recovery secret per Login Grant, independent of its tokens and other grants. Create a random 32-byte exchange ID per new operation even when the grant secret already exists. Wire encoding for both values is canonical unpadded base64url. Persist the exchange ID and recovery secret in the protected local record alongside the source and its sign-in parameters or refresh credential before sending anything. Generate an independent P-256 ECDH key pair per grant, store the private key with the local grant, and reuse its public key across exchanges. The private key stays in the local credential store. Durably replace the predecessor with the returned refresh token before using it for a later refresh. A failed successor write leaves the prepared operation available after restart.

For a capable relay, POST the ordinary URL-encoded authorization-code or refresh form to `/oauth/token` with its usual required fields plus:

| Field | Value |
| --- | --- |
| `recovery_exchange_id` | Encoded exchange ID |
| `recovery_secret` | Encoded per-grant secret |
| `recovery_device_key` | Encoded 65-byte uncompressed SEC 1 P-256 public key |

A supporting installation creates an enrollment during code redemption, or during the first ordinary refresh of a legacy grant. Enrollment, the successor and the returnable recovery record commit together. The ordinary form remains unchanged for a legacy client or an older relay. A request using a new exchange on an enrolled grant must prove knowledge of its existing secret and identify the already enrolled public key. An exact duplicate whose original rotation committed can receive HTTP 409 with `{"error":"recovery_required"}` and must continue through the recovery form.

## Resume an interrupted response

If the client cannot tell whether an initial exchange committed, or cannot save its successor durably, send the following URL-encoded form to the same endpoint. The proof uses HMAC-SHA256 with the 32 decoded recovery secret bytes as the key. Its message is the UTF-8 string `clipp-login-grant-recovery-v2:` concatenated with the canonical encoded exchange ID. Encode the 32-byte result as unpadded base64url.

| Field | Value |
| --- | --- |
| `grant_type` | `clipp_recover_login_grant` |
| `client_id` | The original registered public client |
| `recovery_exchange_id` | The prepared exchange ID |
| `recovery_proof` | The exchange-scoped proof |

- HTTP 200 returns an encrypted envelope containing the OAuth token fields with the **same successor refresh token**. The envelope has an ephemeral P-256 public key (`recovery_public_key`) and the encoded AES-256-GCM result (`recovery_sealed_response`). The relay and the installed client derive the key with P-256 ECDH and HKDF-SHA256, using the decoded exchange ID as salt and `clipp-login-grant-device-response-v2` as info. The result prefixes a 12-byte nonce, appends the GCM tag, and authenticates the decoded exchange ID as additional data. A copied proof can request ciphertext, which the enrolled private key can open. Recovery keeps the current Login Grant and refresh generation. If the original access token has expired, recovery can issue another on the same grant under the existing access lifetime. Repeating a lost recovery response is safe.
- HTTP 404 with `{"error":"exchange_not_found"}` means the requested exchange is not currently visible as committed. Retry only the exact prepared original request, with the same original fields, secret and exchange ID. A commit can become visible just after the 404. The exact retry checks under the existing account and grant locks and returns `recovery_required` if the original wins that race. A generic 404 does not permit resubmission.
- HTTP 401 is a definitive refusal under the current grant and account rules, or after the recovery deadline. Proof for a different exchange, grant or client cannot authorize recovery. Unlike an unproven submission of a consumed refresh credential, a standalone failed recovery request cannot revoke a grant.
- A timeout, unreachable relay, HTTP 429 or HTTP 503 leaves the outcome unresolved. Retain the pending exchange and retry recovery. An unrecognized response, including an old relay's response to a recovery form, cannot authorize sending the predecessor in a legacy form.

The latest recoverable exchange is bound to the current successor generation. The database sets a 24-hour recovery deadline when it commits the exchange. Repeated recovery and access renewal preserve that deadline. A later rotation supersedes the previous returnable result. The opaque exchange ID remains attached to its existing refresh history record, without the outcome or any verifier, until the normal grant history is removed. A known superseded exchange is refused. An initial refresh with the enrolled grant secret and an already consumed credential is also refused if its source or exchange differs. An unproven bearer replay retains the existing revocation behavior. Revocation removes the returnable result and prevents new access, and existing grant/account generation checks and idle and absolute expiry govern recovery. Recovery does not extend any Login Grant deadline. The relay stores a verifier for the per-grant secret and one bounded result containing encrypted tokens per active grant. The recovery proof is verified by digest. At-rest encryption derives a key using the proof and a separate key derived from the relay signing Secret. Neither token bodies nor recovery secrets are stored in cleartext by this protocol. The normal consumed-generation history and strict replay revocation still apply to an old credential without recovery proof.

## Token endpoint observability

Keep request and response bodies for `/oauth/token` out of access logs,
debug capture, trace attributes and WAF audit logs at every TLS termination
point. These bodies can contain authorization codes, refresh tokens and
recovery material. The chart does not configure request-body logging or tracing.
For F5 NGINX, inspect each controller’s effective configuration for custom
request-body log fields, debug logging, body-capturing WAF policy and
OpenTelemetry configuration. Confirm with a synthetic, invalid form containing
a unique non-secret marker and check that the proxy records HTTP status without
the marker in its log and trace destinations. Repeat after ingress or
observability changes.
