package accwire

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A ChangeID built from content is built by ContentChangeID or TextChangeID (changeid.go), which never
// hash a cache mark (#1138, #1579, #1595). This guard fails when another non-test file of apply, accwire
// or accrec imports a hash package, the first step to a ChangeID built from raw bytes, or calls the old
// hashOf. A file that needs a hash for something else is in allowed, with the reason.
func TestOnlyTheChangeIDHelpersHashContent(t *testing.T) {
	hashPkgs := map[string]bool{
		"hash/fnv": true, "hash/maphash": true, "hash/crc32": true, "hash/crc64": true, "hash/adler32": true,
		"crypto/sha256": true, "crypto/sha1": true, "crypto/sha512": true, "crypto/md5": true,
	}
	allowed := map[string]string{
		"accwire/changeid.go": "the helpers themselves",
		"apply/apply.go":      "sha256 of the route path, a session fallback, not a ChangeID",
	}
	seen := map[string]bool{}
	files := 0
	for _, dir := range []string{"../apply", "../accwire", "../accrec"} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			files++
			path := filepath.Join(dir, name)
			rel := filepath.Base(dir) + "/" + name
			f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if !hashPkgs[p] {
					continue
				}
				seen[rel] = true
				if _, ok := allowed[rel]; !ok {
					t.Errorf("%s imports %s. Build a ChangeID with accwire.ContentChangeID or accwire.TextChangeID, which skip cache marks. If this hash is not a ChangeID, add the file to allowed with the reason.", rel, p)
				}
			}
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(src), "hashOf(") {
				t.Errorf("%s calls hashOf. Use accwire.ContentChangeID or accwire.TextChangeID.", rel)
			}
		}
	}
	// The guard must see the code it guards, and an allowed entry must still be needed.
	if files < 10 {
		t.Fatalf("the guard read %d files; it proves nothing", files)
	}
	for rel := range allowed {
		if !seen[rel] {
			t.Errorf("%s is in allowed but no longer imports a hash package; remove it", rel)
		}
	}
}
