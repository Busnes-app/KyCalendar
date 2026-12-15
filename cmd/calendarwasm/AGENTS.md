# Calendar browser cryptography

## Purpose

Build the browser-only Go module used by the hosted web client.

## Ownership

This command owns the JavaScript byte-array bindings. The Go client libraries own their wire formats, cryptography and authorization rules. The web build owns the runtime, hash pin and service-worker checks.

## Local Contracts

- Build for `js/wasm` with the exact Go version in the root module. The server must never import this command.
- Copy bounded inputs from JavaScript and clear Go input buffers after each operation. Return generic failures across the boundary.
- The holder-base operations accept one Calendar-key base. Shared history, inbox and worker-key resolution require the corresponding client verification.

- Booking (`bookingPrepare`, `bookingRemail`, EE14) takes KyPost's key only from `sendingKeys`, which reads the release pins. A cell with no pin returns `unavailable`, so hosted booking fails closed while `kypost-pins.json` pins no cell. Tests substitute a test key; never generate or commit a real pin or key. Results are strings and numbers, with the mail payload in base64, so `syscall/js` can pass them.

## Work Guidance

Use the existing Go client operations for every encoding and cryptographic operation.

## Verification

Run the CI “Client crypto as WebAssembly” command, including this package. The hosted build and Chromium checks exercise the compiled module.

## Child DOX Index

None.
