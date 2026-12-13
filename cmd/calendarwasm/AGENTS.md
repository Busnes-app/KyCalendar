# Calendar browser cryptography

## Purpose

Build the browser-only Go module used by the hosted web client.

## Ownership

This command owns the JavaScript byte-array bindings. The Go client libraries own their wire formats, cryptography and authorization rules. The web build owns the runtime, hash pin and service-worker checks.

## Local Contracts

- Build for `js/wasm` with the exact Go version in the root module. The server must never import this command.
- Copy bounded inputs from JavaScript and clear Go input buffers after each operation. Return generic failures across the boundary.
- The holder-base operations accept one Calendar-key base. Shared history, inbox and worker-key resolution require the corresponding client verification.

- The hosted enrollment request signs the complete batch using a transient enrollment identity. The version-1 keyring payload contains a one-byte version and four independent 32-byte seeds for the slot, device X-Wing, device ML-DSA and device Ed25519 keys. On reload verify the bundle, device and slot chains before opening account and inbox wraps. Unlock verifies and opens the pin chain before returning the personal default-calendar ID and the six safety-number groups from the verified bundle identity. A page wipe clears retained seed buffers.

## Work Guidance

Use the existing Go client operations for every encoding and cryptographic operation.

## Verification

Run the CI “Client crypto as WebAssembly” command, including this package. The hosted build and Chromium checks exercise the compiled module.

## Child DOX Index

None.
