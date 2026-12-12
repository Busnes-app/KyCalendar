package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kycalendar/internal/sealedexport"
)

const exportSigningKeyUsage = `usage:
  kycalendar export-signing-key generate -out <keyfile> [-pub-out <pubkey-file>]
  kycalendar export-signing-key public -in <keyfile> [-out <pubkey-file>]`

// runExportSigningKey manages the operator's offline hybrid (ML-DSA-65 + Ed25519) signing keypair
// used by `kycalendar export-org` to sign sealed export snapshot commitments (`commitment.json`)
// and verified by `kycalendar-open-export -export-key`. Private key material is written with mode
// 0600 and never printed or logged.
func runExportSigningKey(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(exportSigningKeyUsage)
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprintln(stderr, exportSigningKeyUsage)
		return flag.ErrHelp
	case "generate":
		return runExportSigningKeyGenerate(args[1:], stdout, stderr)
	case "public":
		return runExportSigningKeyPublic(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown subcommand %q\n%s", args[0], exportSigningKeyUsage)
	}
}

func runExportSigningKeyGenerate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("export-signing-key generate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "new 0600 file path for the generated private export signing key (required)")
	pubOut := fs.String("pub-out", "", "optional new file path for the base64 export public key (omitted: write public key to stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	outPath := strings.TrimSpace(*out)
	pubPath := strings.TrimSpace(*pubOut)
	if outPath == "" || fs.NArg() > 0 {
		return errors.New("usage: kycalendar export-signing-key generate -out <keyfile> [-pub-out <pubkey-file>]")
	}
	if pubPath != "" {
		if filepath.Clean(outPath) == filepath.Clean(pubPath) {
			return errors.New("-out and -pub-out must be different paths")
		}
		if err := validateNewPublicKeyPath(pubPath); err != nil {
			return err
		}
	}
	priv, err := hybridsig.Generate()
	if err != nil {
		return fmt.Errorf("generate export signing key: %w", err)
	}
	if err := sealedexport.StoreSigningKey(outPath, priv); err != nil {
		return err
	}
	pub := priv.Public()
	pubBytes := sealedexport.EncodePublicKey(pub)
	if pubPath != "" {
		if err := writePublicKeyExclusive(pubPath, pubBytes); err != nil {
			_ = os.Remove(outPath)
			return err
		}
		fmt.Fprintf(stdout, "export signing key generated: %s\nprivate key: %s (mode 0600)\npublic key: %s\n", pub.ID(), outPath, pubPath)
		return nil
	}
	if _, err := stdout.Write(pubBytes); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "export signing key generated: %s (private key written to %s, mode 0600)\n", pub.ID(), outPath)
	return nil
}

func runExportSigningKeyPublic(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("export-signing-key public", flag.ContinueOnError)
	fs.SetOutput(stderr)
	in := fs.String("in", "", "path to the 0600 export signing private key file (or KY_EXPORT_SIGNING_KEY_FILE)")
	out := fs.String("out", "", "optional new file path for the base64 export public key (omitted: write public key to stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	inPath := strings.TrimSpace(*in)
	if inPath == "" {
		inPath = strings.TrimSpace(os.Getenv("KY_EXPORT_SIGNING_KEY_FILE"))
	}
	outPath := strings.TrimSpace(*out)
	if inPath == "" || fs.NArg() > 0 {
		return errors.New("usage: kycalendar export-signing-key public -in <keyfile> [-out <pubkey-file>]")
	}
	if outPath != "" {
		if filepath.Clean(inPath) == filepath.Clean(outPath) {
			return errors.New("-in and -out must be different paths")
		}
		if err := validateNewPublicKeyPath(outPath); err != nil {
			return err
		}
	}
	priv, err := sealedexport.LoadSigningKey(inPath)
	if err != nil {
		return err
	}
	pub := priv.Public()
	pubBytes := sealedexport.EncodePublicKey(pub)
	if outPath != "" {
		if err := writePublicKeyExclusive(outPath, pubBytes); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "export signing public key written to %s (key %s)\n", outPath, pub.ID())
		return nil
	}
	if _, err := stdout.Write(pubBytes); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "export signing key: %s\n", pub.ID())
	return nil
}

func validateNewPublicKeyPath(path string) error {
	clean := filepath.Clean(path)
	base := filepath.Base(clean)
	if path == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("invalid public key output path %q", path)
	}
	if _, err := os.Lstat(clean); err == nil {
		return fmt.Errorf("public key output path already exists: %s", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check public key output path: %w", err)
	}
	return nil
}

// writePublicKeyExclusive creates a new public key file (0644) through a pinned os.Root handle
// with O_EXCL so it never overwrites an existing file or follows a symlink at the target path.
func writePublicKeyExclusive(path string, data []byte) error {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if path == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("invalid public key output path %q", path)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create public key directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open public key directory: %w", err)
	}
	defer root.Close()
	f, err := root.OpenFile(base, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create public key file %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = root.Remove(base)
		return fmt.Errorf("write public key file %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = root.Remove(base)
		return fmt.Errorf("sync public key file %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(base)
		return fmt.Errorf("close public key file %s: %w", path, err)
	}
	return nil
}
