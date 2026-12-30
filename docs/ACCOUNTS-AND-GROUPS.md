# Accounts and groups

[Product overview](../README.md) · [Standalone installation](../INSTALL.md)

Commands and unlinked file paths below are relative to the repository root.

## First sign-in

On an empty database the server creates the local administrator `admin`. Its password is
`KY_ADMIN_PASSWORD` when set; otherwise a generated one is written to
`<data dir>/initial-admin-password` (mode 0600; with Compose, `sudo cat data/initial-admin-password`: the image has no shell or
`cat`) and the log names only the file. Delete the file once you
have changed the password. A database that cannot be read stops startup rather than
bootstrapping a second administrator.

Every bootstrap or `init-admin` password must be replaced, including when
`KY_ADMIN_PASSWORD` supplies it. Operator resets revoke existing sessions, MFA challenges
and app passwords immediately, reactivate local admins and require replacement at the next login. Sign in, enter the current password and a different password
of at least 12 characters, then sign in again. Until replacement, the session can only check
its identity, change the password or sign out; privileged APIs remain blocked. Replacement
revokes existing sessions, MFA transactions and app passwords atomically. Existing accounts
are not retroactively flagged, since the server cannot infer whether they still use a bootstrap password.

## Local everyday accounts

The **People** screen is the everyday way to add and manage local accounts; these commands are for scripts and recovery.

`create-user` makes a local everyday account for testing or for instances without KyIdentity.
The password is read from stdin: `printf '%s\n' "$PW" | kycalendar create-user -username alice`.
The user must change it at first sign-in. An existing name is refused, never reset.

`reset-password` sets a temporary password on any local account, read from stdin the same way:
`printf '%s\n' "$PW" | kycalendar reset-password -username alice`. The role and status stay;
sessions, MFA challenges and app passwords are revoked, and the user must change it at the next
sign-in. SSO accounts are refused: their password lives in KyIdentity.

`init-admin` makes the named local account a break-glass administrator, creating it if needed,
and sets its password, read from stdin the same way:
`printf '%s\n' "$PW" | kycalendar init-admin -username admin`. The password must be replaced at
first sign-in.

`rename-user` renames a local account, keeping its password and role:
`kycalendar rename-user -username admin -to Cal-Admin`. Use it when a KyIdentity user has the
same username as a local account: KyCalendar refuses that sign-in (409) rather than link the two
by name. CalDAV clients of a renamed everyday account must sign in with the new name.

## Two-step verification

KyCalendar has no two-step verification of its own: a second factor is KyIdentity's. Connect
KyIdentity under [Sign-in](#sign-in) and turn it on there. Earlier releases let local accounts
add an authenticator app; this release no longer asks for those codes, so a local account signs
in with its password alone. The stored secrets and recovery codes are kept, unused. Keep the
local administrator's password long and unique, and give everyday people KyIdentity accounts.

## Administrators and group calendars

KyCalendar administrators manage group calendars, access, backups (single-tenant servers only) and the audit log. They never see events and cannot use calendars on their devices. Give a dedicated KyIdentity login the admin role, and keep everyday logins for calendar use.

In KyIdentity, on the KyCalendar app:

1. Create the app role `kycalendar.admin`. Creating an app's first role also stops KyIdentity from sending its global admin role to KyCalendar; until then, a global admin is still not a KyCalendar admin.
2. Assign `kycalendar.admin` to the dedicated administrator login, directly or through a group.
3. For group calendars, enable group delivery on the KyCalendar SCIM connector so groups and their members reach KyCalendar. KyCalendar matches a SCIM user to their KySignOn login by KyIdentity's user ID, so SCIM must come from KyIdentity, not another identity provider.

A role change takes effect at that user's next sign-in, or at once through SCIM, and signs them out of KyCalendar everywhere. After upgrading, SSO administrators sign in again once, so the app role decides who stays an administrator.

In KyCalendar, **Group calendars** lists every group calendar. Create one, then add groups:

- **reader** sees events;
- **editor** creates, changes and deletes events;
- **manager** also renames and recolours the calendar and changes who has access.

A member's phone shows every group calendar they can read under the same app password, read-only below editor. Removing someone from a group cuts their access on their next sync. Deleting a KyIdentity group removes its access and leaves the calendar for you to re-grant or delete. Deleting a calendar needs a sign-in from the last 10 minutes.

**Suite groups.** When KyCalendar signs in through KyIdentity, each group a KyIdentity administrator turns on as a suite group gets its own group calendar here within about a minute, named after the group, with the group's everyday members as editors. KyIdentity decides the members; changes arrive within a minute. A group turned off or deleted in KyIdentity keeps its calendar and events read-only, with no members, for you to re-grant or delete; turning it on again brings back the same calendar. A new group with an old group's name gets a new calendar. The members' group shows in Groups as `suite-group:<id>` and is changed only from KyIdentity.

## People

**People** lists every account. Local accounts (people who sign in with a password) can be edited here; accounts from KyIdentity or SCIM carry a "Managed by ..." badge and change only in the identity provider.

- **Add person**: username, optional display name and email, and Everyday user or Administrator. KyCalendar generates a temporary password and shows it once: give it to the person in person or over another channel you trust, not in the same message as the username. They choose their own password at first sign-in.
- **Reset password** shows a new temporary password once and signs the person out everywhere; their phones stop syncing until they create new app passwords.
- **Make admin / Make user** and **Disable** sign the person out everywhere. Administrators never see calendars. You cannot demote or disable yourself, and nobody can demote or disable the last active local administrator: that account is the way back in when single sign-on is down.
- **Reattach to current sign-in** appears on a single sign-on account bound to an earlier provider or issuer, which the current provider therefore refuses. It binds the account to the current provider and issuer, enables it and signs it out everywhere, keeping its calendars; the person's next sign-in through the provider decides their role. Use it only when you are sure the new provider's account is the same person: whoever the new provider signs in with that account's subject gets the account and its calendars. The confirm names the old and the new binding; if the sign-in settings change before you confirm, KyCalendar refuses and shows the list again. An account your identity provider disabled (through SCIM or the directory webhook) under the current issuer is not offered: restore it in the identity provider. That includes accounts of an issuer you switched away from and back to: they belong to the current issuer again, and SCIM restores them. This is the one change the People screen makes to a synced account.
- Adding an administrator, resetting, changing a role, disabling, enabling and reattaching need a sign-in from the last 10 minutes. There is no delete: disabling keeps the person's calendars.
- SCIM is off until you set `KY_SCIM_TOKEN` (at least 32 characters) in `.env`; that token is the bearer your identity provider's SCIM connector uses. The SCIM screen shows whether one is set, never the token.
- SCIM never sees local accounts, OpenID Connect accounts or accounts of an earlier provider binding: it cannot list, change, disable or delete them, cannot create a synced account with a local account's username (in any case), and cannot add a local account to a synced group.

## Erasing a person

This applies to multi-tenant servers, when KyIdentity reports that a person was deleted with all their
data. KyCalendar then ends their access, removes their username, display name, email address, queued
messages and waiting invitations, and deletes their account with their calendars. A calendar shared with a
group is not deleted: it passes to one of the group's members, a manager first, then an editor, then a
reader. A calendar that is shared only with people directly, not through a group, is deleted.

These can still name the person afterwards:

- **Events in other people's calendars**, handed-over ones included, keep the address of everybody who
  organized or was invited to them. They are the data of the people whose calendars they are in.
- **Invitations and answers in other people's inboxes** that the person sent or that name them, until those
  people deal with them.
- **Messages queued in other organizations** to the person's address, and messages between other people about
  an event the person was invited to. The daily clean-up removes them, after about 30 days at the latest.
- **The guests of other people's video meetings**, as long as the meeting is kept.
- **Booking requests** the person sent through somebody else's booking page.
- **A queued message that names only an address**, if it is older than the person's account, or if another
  account of the same organization, newer or in use, had that address when the message was queued. The daily
  clean-up removes it too.

What KyCalendar keeps is the person's ID at KyIdentity, a random string, so that a sign-in that was under
way doesn't make the account anew. It goes when the organization is deleted, or when another sign-in provider
is set up.

If the account can't be deleted yet, for example while KyMessages can't close a video meeting, it stays
disabled without a name until KyIdentity's next try. Neither SCIM nor an administrator can enable it.

A person who was only deleted in KyIdentity, without their data, keeps their calendars, display name and
email address here; only the username is freed.

## Sign-in

On a self-hosted install without single sign-on, sign in with your local username and password.
If your KyIdentity provider has a readable, non-empty **Suite settings → Email domains** list,
start with your email. A matching domain offers **Continue with** the provider, which sends it
the email as a sign-in hint. Choose **Use a password instead** for a local account, including a
break-glass administrator. Other domains go to the username and password form.

No new Calendar setting is needed on upgrade. If the list is empty or unavailable, the initial
screen shows both the username and password form and the manual **Continue with** link. Generic
OIDC and legacy HTTP KyIdentity installs also use this screen.

On hosted Krotri Calendar, sign-in goes straight to Krotri Account. If sign-in doesn't finish,
choose **Try again**. Hosted staff sign in through Krotri Account too; there is no hosted
password route.

In a self-hosted install, **Sign-in** connects one provider:

- **KyIdentity**: logins with the `kycalendar.admin` app role are administrators (see above), and SCIM users from KyIdentity sign in as themselves.
- **Another OpenID Connect provider** (Keycloak, Authentik, Google, Entra ID and others): everyone who signs in is an everyday user, whatever roles the provider sends. Administrators stay local accounts. An account keeps its email only when the ID token says `email_verified: true`, checked again at every sign-in (an unverified email is removed; upgrading to this version clears the emails stored before, and each person's next sign-in restores a verified one), because the email is who the person invites and answers as. Entra ID often leaves `email_verified` out: map a verified claim to it (in Entra, a claims mapping on the app registration). Provisioning people by SCIM does not help here: a SCIM account signs in only through KyIdentity (see [Administrators and group calendars](#administrators-and-group-calendars)), so beside a generic provider it is a second account nobody can sign in to, and invitations to that email land there. An email that two active accounts share is neither's for invitations.

Register a client with PKCE (S256) at the provider, with the redirect URI the screen shows (`https://<your host>/api/sso/kysignon/callback`), then enter the issuer URL, client ID, client secret (required; only confidential clients are supported) and the button label. **Test** reads the provider's discovery document without saving; **Save** tests again, needs a sign-in from the last 10 minutes, and takes effect at once. The issuer must use HTTPS and must name itself exactly as typed; redirects, loopback and link-local addresses are refused, private LAN addresses are allowed. The secret is stored encrypted under the instance's data key, with the provider, issuer and client ID it was entered for, and never shown again; leave it blank to keep it. It is used only for that registration: if the issuer or client ID changes, on this screen or through `KY_KYSIGNON_ISSUER`/`KY_KYSIGNON_CLIENT_ID`, single sign-on stays off until you enter the new provider's secret, so one provider's secret is never sent to another. A secret saved by a pre-release build of this screen has no such record and must be entered again. Backups carry the settings and the key, so a restore should restore sign-in (not covered by the restore drill).

To end sessions here when someone signs out at the provider, or an administrator ends their login there, also register `https://<your host>/api/sso/kysignon/backchannel-logout` as the client's back-channel logout URI (OpenID Connect Back-Channel Logout; KyIdentity supports it). Without it, a session here lasts until it expires (7 days by default). A logout ends the web sessions of that login, or, when the provider ends every login of the person, their sessions signed in before it, including a sign-in still completing; app passwords on phones and agent tokens are separate and stay until revoked or the account is disabled. The upgrade that adds this signs every single sign-on user out of the web app once, because their older sessions cannot be matched to a provider login; local accounts stay signed in.

Switching provider, or changing the issuer, disables every account of the previous provider (their calendars stay) so that a different provider can never sign in as one of them; the screen states how many before you confirm. Each single sign-on account remembers the provider and issuer it was created under and signs in only through that one, so re-enabling it later (for example from SCIM) does not hand it to the new provider. The issuer is compared exactly: `https://id.example` and `https://id.example/` are different issuers, so adding or removing a trailing slash is a provider change and needs the client secret again. An instance that already ran a pre-release build of this screen with a saved issuer ending in `/` sees its first start of this version as a provider change. On upgrade, accounts that were disabled at that moment are not bound to the current provider and stay refused even if SCIM re-enables them.

Environment variables win: `KY_KYSIGNON_ISSUER` fixes the provider to KyIdentity and locks the issuer; `KY_KYSIGNON_CLIENT_ID` and `KY_KYSIGNON_SECRET` lock their fields but apply only beside the issuer variable. KyIdentity configured through the environment also needs `KY_KYSIGNON_SECRET` (only confidential clients are supported); without it, and without a secret saved on this screen for the same issuer and client ID, single sign-on stays off and the startup log says so. Changing `KY_KYSIGNON_ISSUER` between restarts (or the provider kind) counts as a provider change too; a new client ID or secret does not. Start this version once before changing `KY_KYSIGNON_ISSUER`; the first start binds the current issuer and disables nothing. KyIdentity's directory webhook (`KY_KYSIGNON_HMAC_SECRET`) is applied only while sign-in is bound to KyIdentity; otherwise it is ignored and logged. It reads the signed messages that KyIdentity's directory connector sends now (`X-KySignOn-Signature: v1=…`); the first format is no longer accepted and gets 410 `directory_format_retired`, so update KyIdentity first if yours still sends it. It creates new directory users, updates the display name and email of known ones, ends the sign-ins of somebody whose second factor was reset, and disables or deletes accounts. While KyIdentity has KyCalendar switched off for its people their accounts are paused, and active again afterwards. No message re-activates a disabled account: use **Enable** on the People screen. A message this server can't apply yet gets 503, and KyIdentity sends it again. `KY_SSO_ENABLED=false` switches single sign-on off whatever is saved. An issuer set by the environment is not rediscovered on Save and may be loopback or plain HTTP; Test still reads its discovery document without the address guard, with a 20-second limit and no redirects.

**KyPost.** KyPost links itself when KyIdentity is the sign-in provider (environment, Sign-in screen or
installer, and `KY_SSO_ENABLED` is not `false`) and `KYCALENDAR_KYPOST_URL` and `_SECRET_FILE` are empty: KyCalendar asks KyIdentity
for KyPost's address and the secret the pair shares, using its own sign-in client ID and secret.
Nothing is copied between servers and the secret is kept only in memory. KyCalendar asks again
every hour, after KyPost refuses its signature (KyIdentity rotated the secret) and when the
sign-in settings change. If KyIdentity has no KyPost for KyCalendar, refuses the credentials or
cannot be reached, KyPost is not linked and KyCalendar keeps retrying; a link already made stays
up while KyIdentity is merely unreachable. KyPost's address follows the same rules as an
environment one: `https://` only, no loopback, no private address unless
`KYCALENDAR_KYPOST_ALLOW_PRIVATE` is on. The Sign-in screen shows whether KyPost is connected,
how, why not, and whether scheduling is on.

## Groups

**Groups** lists every group: local ones you create here and, when SCIM is connected, the ones your identity provider syncs (badged "Managed by SCIM"; change those in the identity provider). Create a group, rename it, search for people to add, remove members, or delete it. Only active everyday people can be members: administrators never see calendars. Adding or removing someone reaches their phone at its next sync. Deleting a group removes its members and its access to group calendars (the confirm says how many); the calendars stay. Deleting needs a sign-in from the last 10 minutes.

Names are unique ignoring case. If your identity provider sends a group whose name a local group already has, KyCalendar refuses it and the local group shows a warning: rename the local group and the next sync creates the synced one.

## Rooms and equipment

**Rooms and equipment** defines what people can book by adding it to an event. Each has a kind
(room or equipment), a name, a location, a capacity and equipment tags people filter by; who may
book it (everyone, or only members of chosen groups); whether requests are accepted
automatically when it is free or wait for approvers (active everyday people); the longest
booking; and how many days ahead it can be booked. Disabling keeps its bookings; nobody can book
it again until you enable it. There is no delete. The card shows the calendar address CalDAV
clients use to invite it. The design is
`docs/superpowers/specs/2026-11-15-resource-booking-design.md`.

## Calendar limits

Native clients sync over CalDAV at `/dav/` with an app password. Each user is capped, and so is
the instance; a write past a cap gets 507 Insufficient Storage. Each per-user limit must be
positive or startup fails.

| Variable | Default | Meaning |
|---|---|---|
| `KY_CALENDAR_MAX_OBJECTS_PER_USER` | `20000` | Events across all of a user's calendars. |
| `KY_CALENDAR_MAX_CALENDARS_PER_USER` | `50` | Calendars a user may own. |
| `KY_CALENDAR_MAX_BYTES_PER_USER` | `16777216` (16 MiB), capped at a tenth of `KY_CALENDAR_MAX_BYTES_TOTAL` when that is set (4 MiB with the default total, on both drivers) | Stored event bytes across all of a user's calendars, and separately per group calendar, so no single owner can fill the instance. In multi-tenant mode an org's `max_bytes_per_user` quota from KyIdentity replaces it, and its `max_bytes` bounds the whole org. |
| `KY_CALENDAR_MAX_BYTES_TOTAL` | `41943040` (40 MiB) on SQLite and PostgreSQL; `0` turns it off. Multi-tenant mode has none and refuses any other value | Stored event bytes across every user. |
| `KYCALENDAR_SCHEDULING` | empty (automatic) | Server-side invitations. On, calendar apps hand invitations to the server, people on this instance get them in their calendar, and KyPost mails people outside it. Empty is automatic: on when KyPost is linked at startup, off otherwise. Startup waits up to a minute for a KyIdentity that does not answer yet. `true` or `false` forces it. The choice is made once at startup; restart after linking KyPost to turn automatic scheduling on. One person may invite at most 1000 new people an hour (sending a changed meeting to the same guests does not count); past that, saving answers with the time they can send again. A meeting called off is removed from the calendars of people who never answered it, and kept, marked cancelled and without reminders, for those who did (also when a later change asked them again). |
| `KYCALENDAR_KYPOST_URL` | empty | KyPost's `https://` address. KyPost mails invitations to people outside the instance from the organizer's own mailbox, and hands their replies back. Needs `KYCALENDAR_KYPOST_SECRET_FILE`. Leave both empty to link KyPost through KyIdentity ([Sign-in](#sign-in)); set, they override it. |
| `KYCALENDAR_KYPOST_SECRET_FILE` | empty | A file holding the secret KyCalendar and KyPost share, at least 32 bytes (`openssl rand -hex 32`), mode 600. In Compose, put it in `./data` and name it `/app/data/kypost.secret`. |
| `KYCALENDAR_KYPOST_ALLOW_PRIVATE` | `false` | Let KyPost be on your own network (a private address). Loopback stays refused; `https://` is always required. |

A multi-tenant server has no instance cap and makes no capsules; what follows is about a
single-tenant one. The instance cap exists because a capsule carries at most 256 MiB (the SQLite database travels in
64 MiB parts) and past that every backup fails for everyone; the log warns at 80%. The database
is several times the stored event bytes (indexes, change history, the audit log), so the cap keeps
one tenant from outgrowing every capsule; it does not prove the whole database fits. Raising it
trades that margin away. PostgreSQL capsules carry a SQLite snapshot, so the same default applies
there: an existing PostgreSQL install already above 40 MiB must set a higher value, or new
calendar writes answer 507. The cap is
shared: once it is full, every user's writes get 507 until data is removed, which is visible,
where a backup that silently stopped is not. Keep the per-user cap well below it; deleting a user
deletes their calendars and frees their share.
