# Client troubleshooting logs and managed relay sign-in recovery

Clipp owns the specification and decisions at `.scratch/relay-sign-in-diagnostics/` in the selected client integration checkout. This repository owns the Login Grant and refresh protocol work needed to recover an interrupted rotation on the same installation while preserving replay, expiry and revocation controls.

The [accepted architecture decision](../../docs/adr/0001-recover-interrupted-login-grant-refresh.md) defines the scope of Login Grant Recovery Proof.
