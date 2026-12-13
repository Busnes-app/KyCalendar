package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kycalendar/internal/sealedexport"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// export-signing-key generate creates a 0600 private signing keypair without logging secret bytes,
// exports its public key (to -pub-out or stdout), refuses to overwrite existing files or symlinks,
// and public derives the identical public key from the stored private key. The generated keypair
// signs a real sealed export-org archive that kycalendar-open-export verifies and opens.
func TestExportSigningKeyGeneratePublicAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "keys", "export.key")
	pubFile := filepath.Join(dir, "pub", "export.pub")

	var stdout, stderr bytes.Buffer
	if err := runExportSigningKey([]string{"generate", "-out", keyFile, "-pub-out", pubFile}, &stdout, &stderr); err != nil {
		t.Fatalf("generate: %v\nstderr=%s", err, stderr.String())
	}

	// Private key must be mode 0600 and loadable; secret hex bytes must never appear in output.
	fi, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("stat private key: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("private key mode = %04o, want 0600", fi.Mode().Perm())
	}
	rawKeyFile, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	keyHex := strings.TrimSpace(string(rawKeyFile))
	if len(keyHex) != 2*sealedexport.SigningKeyBytes {
		t.Fatalf("unexpected key file length %d", len(keyHex))
	}
	priv, err := sealedexport.LoadSigningKey(keyFile)
	if err != nil {
		t.Fatalf("LoadSigningKey: %v", err)
	}
	mSeed, eSeed := priv.Seeds()
	combinedOut := stdout.String() + "\n" + stderr.String()
	for _, secret := range []string{keyHex, hex.EncodeToString(mSeed), hex.EncodeToString(eSeed)} {
		if strings.Contains(combinedOut, secret) {
			t.Fatal("export-signing-key generate leaked private key material to output")
		}
	}
	if !strings.Contains(stdout.String(), priv.Public().ID()) {
		t.Fatalf("stdout missing key ID %s:\n%s", priv.Public().ID(), stdout.String())
	}

	// Public key file matches private key's public key.
	pub, err := sealedexport.LoadPublicKey(pubFile)
	if err != nil {
		t.Fatalf("LoadPublicKey: %v", err)
	}
	if pub.ID() != priv.Public().ID() || !bytes.Equal(pub.Bytes(), priv.Public().Bytes()) {
		t.Fatalf("public key mismatch: got %s, want %s", pub.ID(), priv.Public().ID())
	}

	// Overwriting an existing private key or public key is refused without altering existing files.
	if err := runExportSigningKey([]string{"generate", "-out", keyFile, "-pub-out", filepath.Join(dir, "other.pub")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("generate overwrote existing private key")
	}
	freshKey := filepath.Join(dir, "should-not-exist.key")
	if err := runExportSigningKey([]string{"generate", "-out", freshKey, "-pub-out", pubFile}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("generate overwrote existing public key")
	}
	if _, err := os.Lstat(freshKey); !os.IsNotExist(err) {
		t.Fatalf("failed generate left private key behind: %v", err)
	}

	// Same path for -out and -pub-out is refused.
	samePath := filepath.Join(dir, "same.key")
	if err := runExportSigningKey([]string{"generate", "-out", samePath, "-pub-out", samePath}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("generate accepted identical -out and -pub-out")
	}

	// Symlink at -pub-out is refused without modifying the symlink target.
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	symPub := filepath.Join(dir, "sym.pub")
	if err := os.Symlink(victim, symPub); err != nil {
		t.Fatal(err)
	}
	symKey := filepath.Join(dir, "sym.key")
	if err := runExportSigningKey([]string{"generate", "-out", symKey, "-pub-out", symPub}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("generate wrote through symlink at -pub-out")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("victim altered through symlink: %q", b)
	}
	if _, err := os.Lstat(symKey); !os.IsNotExist(err) {
		t.Fatalf("failed symlink generate left private key behind: %v", err)
	}

	// generate without -pub-out emits parseable public key to stdout and key ID to stderr, never leaking private seeds.
	keyFile2 := filepath.Join(dir, "export2.key")
	var out2, err2 bytes.Buffer
	if err := runExportSigningKey([]string{"generate", "-out", keyFile2}, &out2, &err2); err != nil {
		t.Fatalf("generate stdout: %v\nstderr=%s", err, err2.String())
	}
	priv2, err := sealedexport.LoadSigningKey(keyFile2)
	if err != nil {
		t.Fatal(err)
	}
	pub2, err := sealedexport.ParsePublicKey(out2.Bytes())
	if err != nil {
		t.Fatalf("ParsePublicKey(stdout): %v", err)
	}
	if !bytes.Equal(pub2.Bytes(), priv2.Public().Bytes()) {
		t.Fatal("stdout public key did not match generated private key")
	}
	raw2, _ := os.ReadFile(keyFile2)
	if strings.Contains(out2.String()+err2.String(), strings.TrimSpace(string(raw2))) {
		t.Fatal("generate stdout mode leaked private key")
	}

	// public subcommand derives byte-identical public key (both to -out and to stdout, and via env var).
	derivedPubFile := filepath.Join(dir, "derived.pub")
	var pubOut, pubErr bytes.Buffer
	if err := runExportSigningKey([]string{"public", "-in", keyFile, "-out", derivedPubFile}, &pubOut, &pubErr); err != nil {
		t.Fatalf("public -out: %v", err)
	}
	if strings.Contains(pubOut.String()+pubErr.String(), keyHex) {
		t.Fatal("public -out leaked private key")
	}
	origPubBytes, _ := os.ReadFile(pubFile)
	derivedPubBytes, _ := os.ReadFile(derivedPubFile)
	if !bytes.Equal(origPubBytes, derivedPubBytes) {
		t.Fatal("derived public key file differs from generated public key file")
	}
	if err := runExportSigningKey([]string{"public", "-in", keyFile, "-out", derivedPubFile}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("public overwrote existing -out file")
	}
	if err := runExportSigningKey([]string{"public", "-in", keyFile, "-out", symPub}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("public wrote through symlink at -out")
	}

	t.Setenv("KY_EXPORT_SIGNING_KEY_FILE", keyFile)
	var envOut, envErr bytes.Buffer
	if err := runExportSigningKey([]string{"public"}, &envOut, &envErr); err != nil {
		t.Fatalf("public via env: %v", err)
	}
	if !bytes.Equal(envOut.Bytes(), origPubBytes) {
		t.Fatal("public stdout via env differs from generated public key")
	}
	if strings.Contains(envOut.String()+envErr.String(), keyHex) {
		t.Fatal("public stdout leaked private key")
	}

	// Permissive private key file (mode 0644) is refused by public.
	badPermKey := filepath.Join(dir, "badperm.key")
	if err := os.WriteFile(badPermKey, rawKeyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runExportSigningKey([]string{"public", "-in", badPermKey}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("public accepted 0644 private key file")
	}

	// End-to-end: sign a real sealed export-org archive with the generated key and open it with
	// kycalendar-open-export using the derived public key.
	st := openBootstrapStore(t)
	alice := enrollSealed(t, st, "alice")
	exportDir := filepath.Join(dir, "archive")
	if _, err := exportOrg(context.Background(), st, store.DefaultOrg, exportDir, time.Now().UTC(), priv); err != nil {
		t.Fatalf("exportOrg with generated key: %v", err)
	}
	bin := filepath.Join(dir, "kycalendar-open-export")
	if out, err := exec.Command("go", "build", "-o", bin, "../kycalendar-open-export").CombinedOutput(); err != nil {
		t.Fatalf("build kycalendar-open-export: %v\n%s", err, out)
	}
	openedDir := filepath.Join(dir, "opened")
	cmd := exec.Command(bin, "-in", exportDir, "-out", openedDir, "-export-key", derivedPubFile, "-org", string(store.DefaultOrg), "-recovery-code", "-")
	cmd.Stdin = strings.NewReader(alice.code + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("kycalendar-open-export with derived public key failed: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(openedDir, "usr_alice", "cal_alice.ics")); err != nil || !strings.Contains(string(b), "Secret alice dentist") {
		t.Fatalf("opened calendar missing expected event: %v", err)
	}
}
