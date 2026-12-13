// Fetches are outside script SRI. Pass the checked bytes directly to the runtime.
export async function checkedWasm(bytes: ArrayBuffer, pin: string): Promise<ArrayBuffer> {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-384', bytes));
  if ('sha384-' + btoa(String.fromCharCode(...digest)) !== pin) {
    throw new Error('Calendar encryption failed its integrity check.');
  }
  return bytes;
}
