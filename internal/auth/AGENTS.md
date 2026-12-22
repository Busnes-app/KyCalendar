# Auth

## Purpose
Manages user authentication, password policies, session token lifecycle, and anti-abuse CAPTCHA (Proof-of-Work default).

## Ownership
Owns session issuance and verification and client-side PoW verification. There is no local MFA: a second factor is KyIdentity's. The users table keeps its TOTP and recovery-code columns and data, no longer acted on.

## Local Contracts
- Sessions for `must_change_password` users authenticate only GET `/api/auth/me` and POST `/api/auth/change-password` or `/api/auth/logout`; private settings and product actions fail closed. Session issuance is bound to the verified password hash and serialized with replacement.
- Passwords require at least 12 characters (`ValidatePassword`).
- `Session.CreatedAt` is the credential time; `IssueSession` stamps now. No route mints a session from another session.
- `IssueSSOSession` stores the provider's `sid` on the session and dates it (`CreatedAt`) by the time it is given (the ID token's `auth_time`, else `iat` with `Unproven` set: no step-up), so back-channel logout by `sid` or by subject can end it, and fails with `store.ErrSSOSessionEnded`, setting no cookie, when that login was already ended.
- Hosted multi-tenant web sessions enforce a 24 h absolute ceiling (`HardExpiresAt`, cookie `Expires` and `MaxAge` <= 24 h) and an 8 h sliding idle timeout (`ExpiresAt`, debounced by `min(SessionTouchInterval, idleTTL/2)` where `SessionTouchInterval = 5 m`, never sliding past `HardExpiresAt` or changing `CreatedAt`). Export-only sessions remain capped at 1 h absolute (`ExportOnlyTTL`) with no sliding. Single-tenant mode (`SessionIdleTTL == 0`) keeps the 7 d fixed session unchanged.
- Active sessions are stored with SHA-256 hashed tokens and verified against secure HttpOnly / SameSite cookies or Bearer headers. `AuthenticateRequest` uses `SQLStore.GetSessionWithUser` to read the session, user, `orgServes` flag, and live `installer.config` presence in one atomic joined query (skipping separate user lookups, redundant post-user session rechecks, and `InstallerUserAllowed` when `installer.config` is absent in that live snapshot; wrapped stores keep the full `InstallerUserAllowed` call). `IssueSSOSession` always writes empty `ip_address` and `user_agent` (keeping existing columns nullable/empty for zero-downtime rollout).
- `AuthenticateRequest` deletes the session of an account whose org is `store.OrgStopped` (a native one answers `ErrSessionRevoked`), also on an old answer. An org that is `store.OrgUnknown` deletes nothing and returns `ErrOrgUnknown`, which is not `SignedOut`: callers answer 503 and the session works again once a poll answers. An export-only session reads `OrgExportable` the same way.
- Session authentication rejects inactive accounts and deletes their presented session.
- Native sessions (`IssueNativeSession`, Calendar Android C-1) are bearer-only: no cookie, `Native` set, a 30-day hard cap (`store.NativeSessionTTL`) and a 14-day sliding idle window (`store.NativeSessionIdleTTL`) in place of the hosted browser ceiling, and `MFAAt` when the sign-in met the fresh-MFA contract. For a bearer token with no session, `lookupSession` reads the native tombstone: revoked (any delete but the expiry paths, and it stays revoked after the old deadline) is `ErrSessionRevoked` (`401 session_revoked`), deleted by expiry is `store.ErrSessionExpired` (`401 session_expired`), and an unknown token is plain `401`. A native session bound to a device (`DeviceID`) fails every request but sign-out with `ErrDeviceRevoked` once `revoked_devices` names that device; an unbound one (`DeviceID` empty) is outside device revocation and ends only by session revoke or sign-out everywhere. A native session's unsafe requests outside sign-out, the keyring-binding claim and `/api/e2ee/v1/` fail with `ErrNativeWriteRefused`. Deactivating the account of a native session returns `ErrSessionRevoked`.
- PoW solutions must carry unexpired server-signed challenge metadata, signed under `DeriveKey(sessionSecret, "kycalendar:pow")`, never the bare session secret. Each solution verifies once: `VerifyPoWSolution` records its salt in the caller's `PoWSpent` until the challenge expires. At 100 000 entries it drops expired, then random live entries rather than refusing, so a flood cannot fail every login.
- CSRF tokens are HMAC-SHA256 under `DeriveKey(sessionSecret, "kycalendar:csrf")` of `session:<raw session token>` (`SessionCSRFToken`) or `presession:<ky_presession value>` (`PreSessionCSRFToken`), checked in constant time against `X-CSRF-Token`; the `ky_csrf` cookie only carries the token to the SPA and is never compared. `IssueSession` writes the session token and clears `ky_presession`; `IssuePreSession` always mints a fresh random value (HttpOnly, browser-session cookie), never adopting a presented one; `RevokeSession` deletes every session the request presents (bearer token and session cookie, one `DeleteSession` statement), and only then clears the session cookie and issues a pre-session; a failed delete touches no cookie and returns the error.
- `ClientIP` is the one client-address helper: rate limiting and ephemeral failure-audit IP hashing use it (never persisted raw). `X-Forwarded-For` is honoured only when the peer is in `KY_TRUSTED_PROXIES`, walking the chain from the right past trusted hops; `X-Real-IP` is ignored. Each entry may be a bare IP or `ip:port` (Azure App Service/Application Gateway append the port); anything else ends the walk and falls back to the peer.

- Cookie/Bearer authentication rechecks installer-owned identity authority on each request. `TrustedPeer` exposes the same peer allowlist decision used by `ClientIP` for the installer's public network self-check.

- A hosted keyed SSO callback commits its one-use handoff in the session transaction before issuing cookies. Deleting a session deletes its handoff and initial setup grant.

## Verification
- `go test -v ./internal/auth/...`

## Child DOX Index
None.
