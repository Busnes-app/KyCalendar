//go:build js && wasm

package main

import (
	"bytes"
	"syscall/js"
	"testing"

	"github.com/Busnes-app/ky-primitives/xwing"
)

func wasmBytes(t *testing.T, value js.Value) []byte {
	t.Helper()
	if !value.InstanceOf(js.Global().Get("Uint8Array")) {
		t.Fatal("expected bytes from Wasm")
	}
	out := make([]byte, value.Length())
	js.CopyBytesToGo(out, value)
	return out
}

func TestBrowserHandoffAdapter(t *testing.T) {
	gen := operation(0, generate)
	defer gen.Release()
	key := gen.Invoke()
	public, err := xwing.ParsePublicKey(wasmBytes(t, key.Get("publicKey")))
	if err != nil {
		t.Fatal(err)
	}
	info, aad, secret := []byte("handoff info"), []byte("bound coordinates"), []byte("fixture")
	ct, err := xwing.Seal(public, info, aad, secret)
	if err != nil {
		t.Fatal(err)
	}
	open := operation(4, openHandoff)
	defer open.Release()
	if !bytes.Equal(wasmBytes(t, open.Invoke(key.Get("seed"), copyOut(info), copyOut(aad), copyOut(ct))), secret) {
		t.Fatal("handoff did not open")
	}
	if open.Invoke(key.Get("seed"), copyOut(info), copyOut(nil), copyOut(ct)).Get("error").Type() != js.TypeString {
		t.Fatal("accepted wrong coordinates")
	}
	if open.Invoke(js.Null()).Get("error").Type() != js.TypeString {
		t.Fatal("accepted invalid arguments")
	}
}

func TestPersonalBaseBridge(t *testing.T) {
	seed := bytes.Repeat([]byte{7}, 32)
	scope := []byte(`{"org":"a","calendar":"personal","uid":"object-1","version":1,"sequence":"1"}`)
	plaintext := []byte("fixture calendar base")
	cipher, err := sealBase([][]byte{seed, scope, plaintext})
	if err != nil {
		t.Fatal(err)
	}
	wire := wasmBytes(t, cipher.(js.Value))
	if bytes.Contains(wire, plaintext) {
		t.Fatal("plaintext in sealed base")
	}
	plain, err := openBase([][]byte{seed, scope, wire})
	if err != nil || !bytes.Equal(wasmBytes(t, plain.(js.Value)), plaintext) {
		t.Fatal("wrong base after opening")
	}
	if _, err := openBase([][]byte{seed, bytes.Replace(scope, []byte("object-1"), []byte("object-2"), 1), wire}); err == nil {
		t.Fatal("opened base of another object")
	}
}
