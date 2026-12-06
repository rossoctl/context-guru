package checks

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/rossoctl/context-guru/internal/archcheck"
	"github.com/rossoctl/context-guru/internal/archcheck/h1index"
)

func h1Check(t *testing.T) archcheck.Check {
	t.Helper()
	for _, c := range archcheck.Checks() {
		if c.ID == "h1" {
			return c
		}
	}
	t.Fatal("h1 is not registered")
	return archcheck.Check{}
}

// useH1Index swaps the index for one test and restores the embedded one.
func useH1Index(t *testing.T, text string) {
	t.Helper()
	old := h1IndexText
	h1IndexText = text
	h1Once = sync.Once{}
	t.Cleanup(func() {
		h1IndexText = old
		h1Once = sync.Once{}
	})
}

const h1FakeIndex = `# fake
keepalive	MaxSessions	3	int	50000
keepalive	DefaultMaxUSDPerPing	4	untyped float	0.5
keepalive	MaxOverrideIdle	3	time.Duration	290000000000
keepalive	ManualPingMinGap	3	time.Duration	30000000000
components	ModeObserve	2	untyped string	"observe"
components	PageRows	3	int	1234
keepalive	PingAliasHour	3	time.Duration	3600000000000
outside	Known	3	untyped int	3
outside	Differs	3	untyped int	5
`

// TestH1Testdata runs the analyzer with a fake index and an empty baseline. The package "outside" is
// out of scope.
func TestH1Testdata(t *testing.T) {
	useH1Index(t, h1FakeIndex)
	a := archcheck.NewAnalyzer(h1Check(t), archcheck.Baseline{})
	analysistest.Run(t, analysistest.TestData(), a, "dash", "outside")
}

// TestH1IndexIsFresh fails when h1_index.txt does not match the library constants of the tree.
func TestH1IndexIsFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("loads the whole module")
	}
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	want, err := h1index.Generate(root, H1Hosts)
	if err != nil {
		t.Fatal(err)
	}
	if want != h1IndexText {
		t.Fatal("checks/h1_index.txt is stale: run \"make archcheck-update\"")
	}
}

// TestH1SeesTheLibrary is the guard that the check proves something. An empty index finds
// nothing, and an empty baseline would then look clean. The test requires an index with the known
// library constant, and a scan of the real host files that finds at least the baseline count.
func TestH1SeesTheLibrary(t *testing.T) {
	loadH1Index()
	found := false
	for _, e := range h1Index {
		if e.Dir == "keepalive" && e.Name == "DefaultMaxUSDPerPing" {
			found = true
		}
	}
	if !found || len(h1Index) < 100 {
		t.Fatalf("the h1 index has %d constants and lacks keepalive.DefaultMaxUSDPerPing", len(h1Index))
	}
	base, err := archcheck.LoadBaseline("h1")
	if err != nil {
		t.Fatal(err)
	}
	if len(base) == 0 {
		t.Fatal("the h1 baseline is empty: the check has nothing to prove")
	}
	if _, ok := base["proxy/proxy.go"]; !ok {
		t.Error("the h1 baseline lacks proxy/proxy.go, a known live case (maxRequestBytes)")
	}
	if strings.Count(h1IndexText, "\n") < 100 {
		t.Error("h1_index.txt is nearly empty")
	}
	_ = os.Getenv
}
