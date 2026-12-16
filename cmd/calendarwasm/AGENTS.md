# Calendar browser cryptography

## Purpose

Build the browser-only Go module used by the hosted web client.

## Ownership

This command owns the JavaScript byte-array bindings. `internal/clientcore` owns the operations shared with the Android binding (`generate`, `open`, `splitObject` call it). The Go client libraries own their wire formats, cryptography and authorization rules. The web build owns the runtime, hash pin and service-worker checks.

## Local Contracts

- Build for `js/wasm` with the exact Go version in the root module. The server must never import this command.
- Copy bounded inputs from JavaScript and clear Go input buffers after each operation. Return generic failures across the boundary.
- The holder-base operations accept one Calendar-key base. Shared history, inbox and worker-key resolution require the corresponding client verification.

- The hosted enrollment request signs the complete batch using a transient enrollment identity. The version-2 keyring payload contains a one-byte version, four independent 32-byte seeds (slot, device X-Wing, device ML-DSA, device Ed25519) and the 32-byte fingerprint of the enrollment identity: SHA-256 of `contentkey.IdentityTuple(1, public key)`, computed in Wasm (`enrollmentIdentity`) before the page seals the payload. Enrollment refuses a payload pinning another identity. Unlock opens no account or collection key unless the verified bundle head's identity matches the pin (`TestUnlockRefusesASubstitutedIdentity`). On reload verify the bundle, device and slot chains before opening account and inbox wraps. Unlock verifies and opens the pin chain before returning the personal default-calendar ID and the six safety-number groups from the verified bundle identity. A page wipe clears retained seed buffers.
- Booking (`bookingPrepare`, `bookingRemail`, EE14) takes KyPost's key only from `sendingKeys`, which reads the release pins. A cell with no pin returns `unavailable`, so hosted booking fails closed while `kypost-pins.json` pins no cell. Tests substitute a test key; never generate or commit a real pin or key. Results are strings and numbers, with the mail payload in base64, so `syscall/js` can pass them.

## Work Guidance

Use the existing Go client operations for every encoding and cryptographic operation.

- Personal object reads and edits resolve the signed collection chain and wrap for the live account. Reads open only client calendar-key parts; worker-key parts are refused (the page shows a placeholder). Title and notes whose iCalendar-escaped value exceeds `skeleton.MaxPatchValue` bytes are refused at create as well as edit (`items_test.go`). A holder edit folds the existing layers with the title and notes change, preserving the trust map, scheduling state and alarms. Only the skeleton and KCP2 base cross the network.

- Additional personal collections use the web device to sign their create record, account wrap and a proof for the fixed collection-create route.

## Verification

Run the CI “Client crypto as WebAssembly” command, including this package. The hosted build and Chromium checks exercise the compiled module.

## Child DOX Index

None.
