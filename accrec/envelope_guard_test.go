package accrec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/accwire"
)

// A host gets a request's envelope operations from EnvelopeOpsFor and from nothing else (#1865). Two reporters
// gave one system relabel two ChangeID forms in one thread, and the accountant withheld the figure (#1862).
// This guard fails when a file of a host package calls a method named EnvelopeOps (the accountant host/wire
// function, acadapter's wrapper) or imports host/wire. It reads test files too: a host test that builds its
// operations with another reporter proves nothing about the host.
func TestHostsCallOneEnvelopeReporter(t *testing.T) {
	hostDirs := []string{"../proxy", "../proxyapp", "../dash", "../cmd", "../adapters"}
	files, calls := 0, 0
	for _, root := range hostDirs {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			files++
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				if p, _ := strconv.Unquote(imp.Path.Value); p == "github.com/rossoctl/accountant/host/wire" {
					t.Errorf("%s imports %s. Call accrec.EnvelopeOpsFor for envelope operations.", path, p)
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "EnvelopeOps", "envelopeOps":
					t.Errorf("%s calls %s. Call accrec.EnvelopeOpsFor for envelope operations.", path, sel.Sel.Name)
				case "EnvelopeOpsFor":
					calls++
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The guard must see the code it guards, and the proxy must use the entry point.
	if files < 50 {
		t.Fatalf("the guard read %d host files; it proves nothing", files)
	}
	if calls == 0 {
		t.Fatal("no host file calls accrec.EnvelopeOpsFor; the guard or the proxy lost the entry point")
	}
}

// CG_FINGERPRINTS=off reaches the envelope operations: with the switch off no operation carries a fingerprint
// field, with it on they carry them, and the rest of each operation is the same (#1865).
func TestEnvelopeOpsForHonorsTheFingerprintSwitch(t *testing.T) {
	const toolA = `{"name":"a","description":"da","input_schema":{"type":"object"}}`
	const toolAbig = `{"name":"a","description":"da-rewritten-longer","input_schema":{"type":"object"}}`
	body := func(tool, root string) []byte {
		return []byte(`{"tools":[` + tool + `],"system":"you are a bot","messages":[{"role":"user","content":"hi"}],"cache_control":` + root + `}`)
	}
	// One rewrite in place (before and after hashes) and one root relabel to 1h (SetsTTL).
	client := body(toolA, `{"type":"ephemeral"}`)
	forwarded := body(toolAbig, `{"type":"ephemeral","ttl":"1h"}`)

	was := accwire.FingerprintsOn()
	defer accwire.SetFingerprints(was)

	accwire.SetFingerprints(true)
	on := EnvelopeOpsFor(client, forwarded, nil)
	fingerprinted := 0
	for _, o := range on {
		if o.BeforeHash != 0 || o.AfterHash != 0 || o.SetsTTL != "" {
			fingerprinted++
		}
	}
	if len(on) < 2 || fingerprinted != len(on) {
		t.Fatalf("switch on: want every one of >= 2 operations to carry a fingerprint, got %d of %d: %+v", fingerprinted, len(on), on)
	}

	accwire.SetFingerprints(false)
	for _, pre := range [][]byte{nil, client} {
		off := EnvelopeOpsFor(client, forwarded, pre)
		if len(off) != len(on) {
			t.Fatalf("switch off changed the operation count: %d, want %d", len(off), len(on))
		}
		for i, o := range off {
			if o.BeforeHash != 0 || o.AfterHash != 0 || o.SetsTTL != "" || o.InsertedHashes != nil || o.RemovedHashes != nil || o.RemovedSizes != nil {
				t.Errorf("switch off (preDefer set: %v): operation %d carries a fingerprint: %+v", pre != nil, i, o)
			}
			// Only the fingerprint fields differ.
			w := on[i]
			w.BeforeHash, w.AfterHash, w.SetsTTL = 0, 0, ""
			if o.ChangeID != w.ChangeID || o.At != w.At || o.SizeBefore != w.SizeBefore || o.SizeAfter != w.SizeAfter {
				t.Errorf("switch off changed more than the fingerprint: %+v vs %+v", o, w)
			}
		}
	}
}
