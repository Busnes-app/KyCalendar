package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// forbiddenContentKeySymbols are every slot-opening, wrap-opening, key-derivation, or legacy
// KCP1 symbol in internal/contentkey that no server build may ever link or call (EE2, EE11,
// Option 2 Cleanup-1).
var forbiddenContentKeySymbols = []string{
	// Format v2 client-only openers and slot KEK helpers.
	"SecretKEK",
	"SealSlotV2",
	"OpenSlotV2",
	"OpenAccountFromSlotV2",
	"OpenPreviousAccountV2",
	"OpenInboxKeyV2",
	"OpenIdentityKeyV2",
	"OpenSeedV2",
	"OpenWebSession",
	"CompleteDeviceAdd",
	"(*CalendarKey).OpenV2",
	"(*CalendarKey).OpenWorkerKeyV2",
	"OpenEnvelope",
	"OpenComment",
	"OpenPins",
	"openAES",
	"openWith",
	// Removed legacy KCP1 openers and part-list codecs (must never return).
	"OpenSlot",
	"OpenAccount",
	"PassphraseKEK",
	"OpenCalendarSeed",
	"OpenPreviousAccount",
	"EncodeParts",
	"DecodeParts",
}

// forbiddenSkeletonSymbols are client-only base-decoding/merging functions that no server build
// may ever link or call (EE3, EE4).
var forbiddenSkeletonSymbols = []string{
	"DecodeBase",
	"MergeV2",
	"FoldV2",
}

func checkBinaryOpensNoSlot(t *testing.T, buildArgs ...string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kycalendar")
	args := append([]string{"build"}, buildArgs...)
	args = append(args, "-o", bin, ".")
	if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		t.Fatalf("build server (%v): %v\n%s", buildArgs, err, out)
	}
	out, err := exec.Command("go", "tool", "nm", bin).CombinedOutput()
	if err != nil {
		t.Fatalf("read server symbols: %v\n%s", err, out)
	}
	const ckPrefix = "github.com/Busnes-app/kycalendar/internal/contentkey."
	const skPrefix = "github.com/Busnes-app/kycalendar/internal/skeleton."
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		sym := fields[len(fields)-1]
		for _, fn := range forbiddenContentKeySymbols {
			if sym == ckPrefix+fn {
				t.Errorf("server binary links forbidden contentkey symbol %s", sym)
			}
		}
		for _, fn := range forbiddenSkeletonSymbols {
			if sym == skPrefix+fn {
				t.Errorf("server binary links forbidden skeleton symbol %s", sym)
			}
		}
	}
}

// TestServerBuildOpensNoSlot proves that the default server binary links no slot-opening,
// wrap-opening, or KCP1 symbol (E2EE spec P2e, Option 2 Cleanup-1).
func TestServerBuildOpensNoSlot(t *testing.T) {
	checkBinaryOpensNoSlot(t)
}

// TestServerPackagesCallNoSlotOpener structurally scans every non-test Go source file across
// server packages to prove none imports xwing or references any slot-opening, wrap-opening,
// decryption, or legacy KCP1 helper (EE2, EE11, P2e).
func TestServerPackagesCallNoSlotOpener(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	forbiddenIdents := []string{
		"SecretKEK", "SealSlotV2", "OpenSlotV2", "OpenAccountFromSlotV2",
		"OpenPreviousAccountV2", "OpenInboxKeyV2", "OpenIdentityKeyV2", "OpenSeedV2",
		"OpenWebSession", "CompleteDeviceAdd", "OpenV2", "OpenWorkerKeyV2",
		"OpenEnvelope", "OpenComment", "OpenPins",
		"OpenSlot", "OpenAccount", "PassphraseKEK", "OpenCalendarSeed",
		"OpenPreviousAccount", "EncodeParts", "DecodeParts",
		"DecodeBase", "MergeV2", "FoldV2",
	}
	serverDirs := []string{
		"cmd/server",
		"internal/api",
		"internal/store",
		"internal/worker",
		"internal/davbackend",
	}
	fset := token.NewFileSet()
	for _, rel := range serverDirs {
		dir := filepath.Join(repoRoot, rel)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			for _, imp := range file.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				if p == "github.com/Busnes-app/ky-primitives/xwing" {
					t.Errorf("%s: server package must not import %s", path, p)
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if slices.Contains(forbiddenIdents, sel.Sel.Name) {
					pos := fset.Position(sel.Pos())
					t.Errorf("%s:%d: server code must not reference %s", path, pos.Line, sel.Sel.Name)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", rel, err)
		}
	}
}
