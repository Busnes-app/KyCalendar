# Calendar browser cryptography

## Purpose

Build the browser-only Go module used by the hosted web client.

## Ownership

This command owns the JavaScript byte-array bindings. `internal/clientcore` owns the operations shared with the Android binding (`generate`, `open`, `splitObject` call it). The Go client libraries own their wire formats, cryptography and authorization rules. The web build owns the runtime, hash pin and service-worker checks.

## Local Contracts

- Build for `js/wasm` with the exact Go version in the root module. The server must never import this command.
- Copy bounded inputs from JavaScript and clear Go input buffers after each operation. Return generic failures across the boundary. Object operations take at most `calendar.MaxObjectSize` per argument; account operations (unlock, personal items, sharing, `grantTargets`), which carry the pin history and contacts' public chains, take at most `accountInput` (32 MiB). Results are plain maps, slices of `any` and strings so `syscall/js` can convert them; tests call the exported binding.
- The holder-base operations accept one Calendar-key base. Shared history, inbox and worker-key resolution require the corresponding client verification.

- The hosted enrollment request signs the complete batch using a transient enrollment identity. The version-2 keyring payload contains a one-byte version, four independent 32-byte seeds (slot, device X-Wing, device ML-DSA, device Ed25519) and the 32-byte fingerprint of the enrollment identity: SHA-256 of `contentkey.IdentityTuple(1, public key)`, computed in Wasm (`enrollmentIdentity`) before the page seals the payload. Enrollment refuses a payload pinning another identity. Unlock opens no account or collection key unless the verified bundle head's identity matches the pin (`TestUnlockRefusesASubstitutedIdentity`). On reload verify the bundle, device and slot chains before opening account and inbox wraps. Unlock verifies and opens the pin chain before returning the personal default-calendar ID and the six safety-number groups from the verified bundle identity. A page wipe clears retained seed buffers.
- Booking (`bookingPrepare`, `bookingRemail`, EE14) takes KyPost's key only from `sendingKeys`, which reads the release pins. A cell with no pin returns `unavailable`, so hosted booking fails closed while `kypost-pins.json` pins no cell. Tests substitute a test key; never generate or commit a real pin or key. Results are strings and numbers, with the mail payload in base64, so `syscall/js` can pass them.

## Work Guidance

Use the existing Go client operations for every encoding and cryptographic operation.

- Personal object reads and edits resolve the signed collection chain and wrap for the live account. A verified collection key is cached by the SHA-256 of the exact snapshot bytes (at most 32, reset by unlock and wipe), so a page of items verifies the sharing chains once (`TestPersonalItemCollectionCache`). Reads open only client calendar-key parts; worker-key parts are refused (the page shows a placeholder). Title and notes whose iCalendar-escaped value exceeds `skeleton.MaxPatchValue` bytes are refused at create as well as edit (`items_test.go`). A holder edit folds the existing layers with the title and notes change, preserving the trust map, scheduling state and alarms. Only the skeleton and KCP2 base cross the network.

- Additional personal collections use the web device to sign their create record, account wrap and a proof for the fixed collection-create route.

- Sharing (`shareCalendar`) verifies every served contact chain, folds the account's pin chain and returns ordered signed writes with one proof each: a first-use contact pin (`PlanPinContacts`), the grant, then the key wrap. A key-change block returns the contact's safety number and no writes. The browser keeps no chain store, so the fold also counts bundle heads carried as evidence by this signer's own pin records; otherwise a server dropping old bundle records could turn a key change into a silent first use. Capacity (owner option A, 15 Dec): an account pins at most `maxContacts` (50) members, because every operation folds the whole pin history. A share that would pin a 51st, or whose new pin or grant would push the next request past half of `accountInput`, returns `full` and no writes. Finishing a share whose pin and grant are already saved is always allowed. The typed address must equal the verified bundle's signed `email` (case-insensitive) or the result is `mismatch` with no writes; the lookup only names an account. A grant is planned only when the held role differs, so pins and grants read at different moments never plan a duplicate grant. A promotion is a new grant and counts against the budget. Lowering an editor to reader returns `downgrade` and no writes (`TestSharingCapacity`). Pin checkpoints, which lift the cap, are a later W4 item. Served contact chains count only if their verified bundle head is the identity the account pinned for that member (`confirmContacts`): sharing refuses any other served member that doesn't match, and so does every collection load. The account keeps its folded pins, set at unlock and refreshed by `loadPins` (which drops cached collection keys); wipe clears them. It also remembers every pin record verified this session (`seenPins`). A later history, whether in a share or a `loadPins`, must contain them all, so the server can't roll the store back to before a member was confirmed. A rollback writes nothing and leaves the retained pins unchanged (`TestShareRefusesRolledBackPins`, `TestLoadPinsRefusesRollBack`). A share that signs a new pin retains it at once, before returning its writes (`pendingPins`, `seenPins`, `pins`). If a later served history lacks one of this session's own signed pins (a lost write or a rollback), its trust is folded back in and a share re-sends it first (`TestNewContactTrustHoldsBeforeReload`, `TestLostPinWriteIsResent`). Enrollment's genesis pins come in at unlock, and calendar creation writes no pins, so no other write creates trust. A typed address that a pinned bundle of another member already carries returns `mismatch` with no writes (`TestShareRefusesAnAddressPinnedToAnotherMember`, `TestCollectionRefusesUnconfirmedMembers`). `grantTargets` returns unverified account IDs that only choose which chains to fetch. Collection snapshots of a shared calendar carry its grants and contacts.

## Verification

Run the CI “Client crypto as WebAssembly” command, including this package. The hosted build and Chromium checks exercise the compiled module.

## Child DOX Index

None.
