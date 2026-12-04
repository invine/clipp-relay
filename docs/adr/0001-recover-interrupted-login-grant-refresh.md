---
status: accepted
date: 2026-12-03
---

# Recover an interrupted refresh using proof scoped to one Login Grant

The relay can commit a single-use refresh before the client receives or durably saves its replacement credential. An installation may keep a separate recovery secret for each Login Grant and use it to prove ownership of an interrupted refresh of that grant. This allows the installation to resume after interruption while keeping misuse of a consumed refresh credential subject to replay controls.

## Scope

- Enroll new grants during sign-in. Let an existing client with a usable refresh credential enroll its grant during an ordinary refresh. The first enrollment itself must tolerate a lost response on supporting clients and relays.
- Bind recovery to the grant and interrupted exchange. Apply current account policy, expiry and revocation at every recovery. The recovery response must be encrypted to the installation key registered on the Login Grant. The recovery window closes 24 hours after the exchange commits and cannot be extended by recovery. The proof grants no authority over another grant or over the portal. Keep unrelated grants unlinkable by this proof.
- Preserve the current single-use behavior for clients and relays using the legacy protocol. Advertise or negotiate support before relying on recovery. A client with an ambiguous outcome must use the agreed recovery operation before it considers presenting an old credential again.
- Grant recovery changes the lost-response and bearer-only assumptions of the [managed relay service specification](../../.scratch/managed-relay-service/spec.md). Grant lifetimes and Device Identity semantics continue to follow that specification. An installation that permanently loses every usable credential and recovery secret needs interactive authorization.

The user approved this scope in round 3 of the Clipp planning interview on 2026-12-03. The choice of proof protocol, durable state, and wire format belongs to detailed design. Review that design against replay, parallel attempts, rollback and interrupted enrollment before enabling recovery.
