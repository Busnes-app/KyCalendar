package sealedexport

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func hexSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestSigningAndPublicKeyRoundTrip(t *testing.T) {
	priv, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "export-signing.key")
	if err := StoreSigningKey(keyPath, priv); err != nil {
		t.Fatalf("StoreSigningKey: %v", err)
	}
	// Refuses overwrite.
	if err := StoreSigningKey(keyPath, priv); err == nil {
		t.Fatal("StoreSigningKey overwrote existing key file")
	}
	loaded, err := LoadSigningKey(keyPath)
	if err != nil {
		t.Fatalf("LoadSigningKey: %v", err)
	}
	if loaded.Public().ID() != priv.Public().ID() {
		t.Fatalf("loaded key ID %q != %q", loaded.Public().ID(), priv.Public().ID())
	}

	// Permissive key file mode must be refused.
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSigningKey(keyPath); err == nil {
		t.Fatal("LoadSigningKey accepted 0644 key file")
	}

	// Public key parses from base64, hex, and raw encodings.
	pub := priv.Public()
	for name, data := range map[string][]byte{
		"base64": EncodePublicKey(pub),
		"hex":    []byte(hex.EncodeToString(pub.Bytes()) + "\n"),
		"raw":    pub.Bytes(),
	} {
		parsed, err := ParsePublicKey(data)
		if err != nil || parsed.ID() != pub.ID() {
			t.Fatalf("ParsePublicKey(%s): %v", name, err)
		}
		p := filepath.Join(dir, name+".pub")
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		fromFile, err := LoadPublicKey(p)
		if err != nil || fromFile.ID() != pub.ID() {
			t.Fatalf("LoadPublicKey(%s): %v", name, err)
		}
	}
	if _, err := ParsePublicKey([]byte("not-a-key")); err == nil {
		t.Fatal("ParsePublicKey accepted garbage")
	}
}

func TestCommitmentSignAndVerifyRejectsTampering(t *testing.T) {
	priv, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	other, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	base := func() Commitment {
		mf := MemberFile("usr_alice")
		cf := CalendarsDir + "/cal_alice.json"
		files := []CommittedFile{
			{Path: DirectoryFile, Size: 10, SHA256: hexSHA("dir")},
			{Path: ManifestFile, Size: 20, SHA256: hexSHA("man")},
			{Path: cf, Size: 30, SHA256: hexSHA("cal")},
			{Path: mf, Size: 40, SHA256: hexSHA("mem")},
		}
		c := Commitment{
			Format:     Format,
			OrgID:      "org-1",
			ExportedAt: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC),
			Files:      files,
			Members:    []string{"usr_alice"},
			Calendars: []CommittedCalendar{{
				ID:       "cal_alice",
				File:     cf,
				KeyHeads: []string{hexSHA("head1")},
			}},
			Chains: CommittedOrgChains{
				Accounts: map[string]CommittedAccountChains{
					"usr_alice": {
						BundleHeads: []string{hexSHA("b1")},
						DeviceHeads: []string{hexSHA("d1")},
						SlotHeads:   []string{hexSHA("s1")},
					},
				},
			},
		}
		if err := SignCommitment(&c, priv); err != nil {
			t.Fatalf("SignCommitment: %v", err)
		}
		return c
	}

	c := base()
	if err := VerifyCommitment(&c, priv.Public()); err != nil {
		t.Fatalf("VerifyCommitment valid: %v", err)
	}
	if err := VerifyCommitment(&c, other.Public()); err == nil {
		t.Fatal("VerifyCommitment accepted wrong public key")
	}

	mutations := map[string]func(*Commitment){
		"org_id":      func(c *Commitment) { c.OrgID = "org-2" },
		"exported_at": func(c *Commitment) { c.ExportedAt = c.ExportedAt.Add(time.Second) },
		"file_hash":   func(c *Commitment) { c.Files[0].SHA256 = hexSHA("tampered") },
		"file_size":   func(c *Commitment) { c.Files[0].Size++ },
		"cal_id":      func(c *Commitment) { c.Calendars[0].ID = "cal_other" },
		"cal_head":    func(c *Commitment) { c.Calendars[0].KeyHeads[0] = hexSHA("old-head") },
		"acct_head": func(c *Commitment) {
			c.Chains.Accounts["usr_alice"] = CommittedAccountChains{BundleHeads: []string{hexSHA("b0")}}
		},
		"sig_bit": func(c *Commitment) { c.Signature[len(c.Signature)-1] ^= 1 },
		"commit_file": func(c *Commitment) {
			c.Files = append([]CommittedFile{{Path: CommitmentFile, Size: 1, SHA256: hexSHA("x")}}, c.Files...)
		},
		"traversal": func(c *Commitment) { c.Files[0].Path = "../escape" },
	}
	for name, mut := range mutations {
		t.Run(name, func(t *testing.T) {
			m := base()
			mut(&m)
			if err := VerifyCommitment(&m, priv.Public()); err == nil {
				t.Fatalf("VerifyCommitment accepted mutation %s", name)
			}
		})
	}

	// Duplicate case-folding file path must be rejected even before signing.
	bad := base()
	bad.Files = append(bad.Files, CommittedFile{Path: strings.ToUpper(ManifestFile), Size: 20, SHA256: hexSHA("man")})
	if err := SignCommitment(&bad, priv); err == nil {
		t.Fatal("SignCommitment accepted case-colliding duplicate file path")
	}
}
