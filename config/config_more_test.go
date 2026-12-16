package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/rossoctl/context-guru/components"
	_ "github.com/rossoctl/context-guru/components/all"
)

func TestBuildUnknownComponentErrors(t *testing.T) {
	c, err := LoadBytes([]byte("pipeline: [nonesuch]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Build(nil); err == nil {
		t.Fatal("Build must error on an unregistered component")
	}
}

func TestBuildEmptyPipeline(t *testing.T) {
	c, _ := LoadBytes([]byte("preset: off\n"))
	p, err := c.Build(nil)
	if err != nil || p == nil {
		t.Fatalf("the off preset should build a no-op pipeline: %v", err)
	}
}

// TestBuildMarshalsComponentBlock exercises the components:<name> config-block
// marshal path in Build (the raw block is handed to the constructor).
func TestBuildMarshalsComponentBlock(t *testing.T) {
	c, err := LoadBytes([]byte("pipeline: [collapse]\ncomponents:\n  collapse: {max_tokens: 123}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Build(nil); err != nil {
		t.Fatalf("build with a component config block failed: %v", err)
	}
}

// buildTagged names components that only register under a build tag, so a default
// pure-Go build legitimately does not have them. `skeleton` needs `cg_skeleton`
// (tree-sitter), and neither the Makefile nor CI passes that tag — so a preset naming
// it cannot build here. That is the tag, not a typo, which is why the test below skips
// buildTagged lists components that only exist in a tagged build. A preset naming one is a
// FAILURE, not an excuse (see the loop below) — this map exists so the failure can say why.
var buildTagged = map[string]bool{"skeleton": true}

// Every preset must actually BUILD. A name-list is only a promise until the registry
// resolves it, and a rich preset's embedded YAML doc is only valid until something
// decodes it — both fail at BOOT in production, so a typo in either is otherwise found
// by a deployment that dies on startup rather than by CI.
func TestEveryPresetBuilds(t *testing.T) {
	registered := map[string]bool{}
	for _, n := range components.Names() {
		registered[n] = true
	}
	for name := range presets {
		t.Run(name, func(t *testing.T) {
			pipeline, _ := PresetPipeline(name)
			// NOT a skip. A preset is a promise that one word of config works, and it is
			// resolved in whatever binary the user is running — so a preset that names a
			// tag-gated component is broken FOR EVERY USER of the default build, which is
			// exactly the failure this test was written to catch. Skipping it is how
			// `preset: coding` shipped naming `skeleton` and died at boot with
			// `unknown component "skeleton"` for anyone who selected it.
			//
			// A tag-gated component is welcome to exist; a DEFAULT-BUILD preset may not
			// depend on one. If a tagged build ever needs its own preset, give it a
			// separate name declared in the tagged file.
			for _, comp := range pipeline {
				if buildTagged[comp] && !registered[comp] {
					t.Fatalf("preset %q names %q, which is behind a build tag and is not in this build: "+
						"every user selecting this preset gets a boot failure", name, comp)
				}
			}
			c, err := LoadBytes([]byte("preset: " + name + "\n"))
			if err != nil {
				t.Fatalf("LoadBytes(preset: %s): %v", name, err)
			}
			if _, err := c.Build(nil); err != nil {
				t.Fatalf("Build(preset: %s): %v", name, err)
			}
		})
	}
}

// A rich preset carries tuned per-component settings, but /compact?preset= resolves
// names through PresetPipeline, which reads the plain `presets` map. So every rich
// preset needs an entry there too, and the two pipelines must agree — otherwise the
// same preset name means one thing in a config file and another over HTTP.
func TestRichPresetsAgreeWithTheNameList(t *testing.T) {
	for name, doc := range presetConfigs {
		listed, ok := PresetPipeline(name)
		if !ok {
			t.Errorf("rich preset %q has no `presets` entry, so ?preset=%s will not resolve", name, name)
			continue
		}
		c, err := LoadBytes([]byte(doc))
		if err != nil {
			t.Errorf("rich preset %q does not parse: %v", name, err)
			continue
		}
		if strings.Join(c.Pipeline, ",") != strings.Join(listed, ",") {
			t.Errorf("preset %q disagrees with itself: rich doc %v vs name-list %v",
				name, c.Pipeline, listed)
		}
	}
}

func TestNewStoreNonNil(t *testing.T) {
	c, _ := LoadBytes([]byte("store: {ttl_seconds: 5}\n"))
	if c.NewStore() == nil {
		t.Fatal("NewStore returned nil")
	}
}

// The lossless trio leads every preset that does deterministic work. All three
// verify-then-adopt, so there is no risk argument for leaving one out — and both
// omissions this asserts against were real: textclean shipped in `general` alone while
// half of all corpus messages carried ANSI, and searchfold shipped in NO preset at all,
// fully written and round-trip verified, folding nothing.
func TestLosslessFoldsAreInEveryWorkingPreset(t *testing.T) {
	// off/summarize/agentdiet are excluded BY DESIGN: off is the A-B control, summarize
	// restructures the transcript alone, and agentdiet reproduces a published baseline
	// whose whole claim is what ONE reflection achieves — stacking folds beside it would
	// reduce the same outputs first and there would be nothing left to attribute.
	// summarizer1509 is exempt for exactly summarize's reason — it IS summarize, configured as the
	// cache-unaware no-reuse reference arm, and it restructures the transcript alone.
	exempt := map[string]bool{"off": true, "summarize": true, "summarizer1509": true, "agentdiet": true}
	for name, pipeline := range presets {
		if exempt[name] {
			continue
		}
		has := map[string]bool{}
		for _, c := range pipeline {
			has[c] = true
		}
		for _, want := range []string{"format", "textclean"} {
			if !has[want] {
				t.Errorf("preset %q is missing the lossless fold %q: %v", name, want, pipeline)
			}
		}
		// searchfold needs tool-output traffic to fold; `mcp` carries none worth folding.
		if name != "mcp" && !has["searchfold"] {
			t.Errorf("preset %q is missing searchfold: %v", name, pipeline)
		}
	}
}

// toon acted 0 times on 5,752 production requests and converted 0 candidates in 11.67M
// measured tokens, at 1.53 ms + one TextTokens call per tool message. It stays REGISTERED
// (tabular traffic can opt in) but no preset may pay for it by default.
//
// house/housellm are exempt because an operator asked for toon in them explicitly, knowing
// the number above. The measurement is not retracted and the rule still holds everywhere
// else: what an exemption buys is that adding toon to a THIRD preset still has to be a
// decision somebody makes here, rather than something that quietly spreads.
//
// conservative/medium/high/xhigh/ultrahigh are exempt for the same reason as house/housellm: they carry
// house's or housellm's pipeline verbatim, toon included, rather than re-deriving it.
func TestToonIsInNoPreset(t *testing.T) {
	byOperatorRequest := map[string]bool{
		"house": true, "housellm": true,
		"conservative": true, "medium": true, "high": true, "xhigh": true, "ultrahigh": true,
	}
	for name, pipeline := range presets {
		if byOperatorRequest[name] {
			continue
		}
		for _, c := range pipeline {
			if c == "toon" {
				t.Errorf("preset %q still ships toon: %v", name, pipeline)
			}
		}
	}
	for name, doc := range presetConfigs {
		if byOperatorRequest[name] {
			continue
		}
		if strings.Contains(doc, "toon") {
			t.Errorf("rich preset %q still ships toon", name)
		}
	}
	// The exemption list may not name a preset that does not exist, and may not name one
	// that no longer ships toon. The first would silently widen the rule the next time
	// somebody adds a preset with that name; the second leaves a standing permission for a
	// component nobody is running any more, which is how an exemption outlives its reason.
	// Asserted because the first version of this check only covered the first case.
	for name := range byOperatorRequest {
		p, ok := presets[name]
		if !ok {
			t.Errorf("toon exemption names %q, which is not a preset", name)
			continue
		}
		has := false
		for _, c := range p {
			if c == "toon" {
				has = true
			}
		}
		if !has {
			t.Errorf("preset %q is exempted from the toon rule but no longer runs toon; "+
				"drop the exemption rather than leaving a standing permission", name)
		}
	}
}

// linecap must sit last in every preset that runs it. The mechanism
// is asserted in components/offload (TestLinecapYieldsToAnEarlierOffloader), but the mistake
// that actually happened was an ORDERING one: every Offload leaves a marker and every Offload
// skips marker-bearing content, so a modest reducer ahead of a drastic one takes its candidate
// away. Measured on `general` over 1,795 real captured requests, linecap 7th saved 5,524,476
// tokens — worse than the 5,556,801 with no linecap at all — against 5,811,621 placed last.
func TestLinecapRunsLastAmongTheOffloaders(t *testing.T) {
	for name, pipeline := range presets {
		for i, c := range pipeline {
			if c != "linecap" {
				continue
			}
			if i != len(pipeline)-1 {
				t.Errorf("preset %q runs linecap at %d of %v; it must be last, "+
					"or it steals candidates from the heavier offloaders", name, i, pipeline)
			}
		}
	}
}

// TestRemovedCachePresetFailsOpen holds the removed `cache` preset to what an old config needs: it
// loads with a warning, runs no component, and is no longer a preset. The same name from the
// --preset flag goes through the same loader.
func TestRemovedCachePresetFailsOpen(t *testing.T) {
	if _, ok := presets["cache"]; ok {
		t.Fatal("preset `cache` is retired but still in the presets map")
	}
	if p, ok := PresetPipeline("cache"); !ok || len(p) != 0 {
		t.Fatalf("PresetPipeline(cache) = %v, %v; want empty, true", p, ok)
	}
	for _, doc := range []string{
		"preset: cache\n",
		"preset: cache\ncache:\n  keepalive: true\n",
		"preset: cache\npipeline: [format]\n",
	} {
		c, err := LoadBytes([]byte(doc))
		if err != nil {
			t.Fatalf("%q must load: %v", doc, err)
		}
		want := 0
		if strings.Contains(doc, "format") {
			want = 1
		}
		if len(c.Pipeline) != want {
			t.Errorf("%q: pipeline %v, want %d component(s)", doc, c.Pipeline, want)
		}
		if err := Validate([]byte(doc)); err != nil {
			t.Errorf("%q: Validate must accept it: %v", doc, err)
		}
	}
	if _, err := LoadBytes([]byte("preset: nonesuch\n")); err == nil {
		t.Error("an unknown preset must still fail")
	}
}

// A stored config that still names the removed cachesplit component must load, run the rest of its
// pipeline and drop the name with a warning.
func TestRemovedCachesplitIsDroppedNotRejected(t *testing.T) {
	doc := "pipeline: [format, cachesplit, dedup]\ncomponents:\n  cachesplit: {}\n"
	c, err := LoadBytes([]byte(doc))
	if err != nil {
		t.Fatalf("a config naming cachesplit must load: %v", err)
	}
	if got := strings.Join(c.Pipeline, ","); got != "format,dedup" {
		t.Errorf("pipeline = %q, want format,dedup", got)
	}
	if _, ok := c.Components["cachesplit"]; ok {
		t.Error("the cachesplit config block was not dropped")
	}
	if err := Validate([]byte(doc)); err != nil {
		t.Errorf("Validate must accept it: %v", err)
	}
	if err := Validate([]byte("pipeline: [cachesplit]\n")); err != nil {
		t.Errorf("Validate must accept a pipeline of only cachesplit: %v", err)
	}
}

// The housellm per-output floor is a MEASUREMENT, so this guard carries the measurement rather than
// the number, and any future edit has to argue with the data instead of with a literal.
//
// Own cost per million tokens saved, by candidate size, over 873 production extraction calls:
//
//	<1k $79.75 · 1-2k $32.41 · 2-3k $14.27 · 3-5k $15.76 · 5-8k $10.70 · 8-15k $4.05 · >=15k $11.56
//
// A removed token is worth one cache_write NOW plus one cache_read on each of the k-1 LATER turns
// that replay it, and k is not a constant: per session it ran p10 3.80 / median 27.11 / p90 70.46
// over the 70 sessions that saved anything. At write $4.755 and read $0.3814 per MTok that is
// $5.82 (p10) / $14.71 (median) / $31.25 (p90).
//
// USE THE P90 AS THE CEILING, and this is the correction the first version of this guard needed: it
// named a constant `intervalTop` and gave it $14.71, which is the MEDIAN. With the median standing in
// for the top the rule below selects 5000; with the real p90 it selects 2000. The number moved three
// times on the same 873 calls -- an imported k=12 from another corpus, then k=12 again through a
// mislabelled band, then the median through this constant's NAME -- so treat the endpoint as the part
// most likely to be wrong.
//
// A LOWER BOUND, not an equality. A higher floor only ever DECLINES, so it cannot hurt the agent, and
// the bands are non-monotonic in cost (2-3k at $14.27 is cheaper than 3-5k at $15.76) which means the
// ordering is inside the noise of 25-359 calls per band. Asserting equality would pin the literal to
// a rule fitting that noise; asserting the bound pins only what the measurement actually supports.
func TestHousellmFloorClearsTheBandsThatLoseAtEveryK(t *testing.T) {
	const p90TokenValue = 31.25 // $/MTok on a TOP-DECILE session: the ceiling, not the median
	bands := []struct {
		from, to int // to == 0 marks the open-ended top band
		perMTok  float64
	}{
		{0, 1000, 79.75}, {1000, 2000, 32.41}, {2000, 3000, 14.27}, {3000, 5000, 15.76},
		{5000, 8000, 10.70}, {8000, 15000, 4.05}, {15000, 0, 11.56},
	}
	floor := 0
	for _, b := range bands {
		// The open-ended band has no upper edge to raise a floor to, so it can never set one --
		// and treating its sentinel as a token count would demand a floor of that size and
		// silently disable the component.
		if b.to == 0 || b.perMTok <= p90TokenValue {
			continue
		}
		if b.to > floor {
			floor = b.to // loses even on a top-decile session
		}
	}
	if floor <= 0 || floor >= 15000 {
		t.Fatalf("derived floor %d is not a real band edge; the table or the ceiling is wrong", floor)
	}
	cfg, err := LoadBytes([]byte("preset: housellm\n"))
	if err != nil {
		t.Fatalf("load housellm preset: %v", err)
	}
	node, ok := cfg.Components["extract_llm"]
	if !ok {
		t.Fatal("housellm no longer configures extract_llm; this guard is testing nothing")
	}
	var got struct {
		MinTokens int `yaml:"min_tokens"`
	}
	if err := node.Decode(&got); err != nil {
		t.Fatalf("decode extract_llm block: %v", err)
	}
	if got.MinTokens < floor {
		t.Errorf("housellm ships min_tokens: %d, below the measured floor of %d. Bands under %d cost "+
			"$32.41-$79.75 per MTok saved against $%.2f on even a top-decile session, so a call there "+
			"loses money whatever k turns out to be. Move the table with a new measurement, not the "+
			"literal alone.", got.MinTokens, floor, floor, p90TokenValue)
	}
}

// `expand.fixed_restore` reaches the pipeline every host holds per tenant, and is off unless set.
func TestExpandFixedRestoreReachesThePipeline(t *testing.T) {
	for doc, want := range map[string]bool{
		"preset: off\n": false,
		"preset: off\nexpand:\n  fixed_restore: true\n": true,
	} {
		c, err := LoadBytes([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := c.Build(nil)
		if err != nil {
			t.Fatal(err)
		}
		if pipe.FixedRestore() != want {
			t.Errorf("%q: FixedRestore() = %v, want %v", doc, pipe.FixedRestore(), want)
		}
	}
	if _, err := LoadBytes([]byte("expand:\n  fixed_restor: true\n")); err == nil {
		t.Error("a typo'd expand key was accepted")
	}
}

// `expand.inband_breakpoint` (#784) is off unless set.
func TestExpandInBandBreakpointReachesThePipeline(t *testing.T) {
	for doc, want := range map[string]bool{
		"preset: off\n": false,
		"preset: off\nexpand:\n  inband_breakpoint: true\n":  true,
		"preset: off\nexpand:\n  inband_breakpoint: false\n": false,
	} {
		c, err := LoadBytes([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := c.Build(nil)
		if err != nil {
			t.Fatal(err)
		}
		if pipe.InBandBreakpoint() != want {
			t.Errorf("%q: InBandBreakpoint() = %v, want %v", doc, pipe.InBandBreakpoint(), want)
		}
	}
}

// `cache.tail_breakpoint` (#795) is on unless set to false, and never on an empty pipeline.
func TestCacheTailBreakpointReachesThePipeline(t *testing.T) {
	for doc, want := range map[string]bool{
		"preset: conservative\n":                                   true,
		"preset: conservative\ncache:\n  tail_breakpoint: true\n":  true,
		"preset: conservative\ncache:\n  tail_breakpoint: false\n": false,
		"preset: off\n": false,
		"preset: off\ncache:\n  tail_breakpoint: true\n": false,
	} {
		c, err := LoadBytes([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		pipe, err := c.Build(nil)
		if err != nil {
			t.Fatal(err)
		}
		if pipe.TailBreakpoint() != want {
			t.Errorf("%q: TailBreakpoint() = %v, want %v", doc, pipe.TailBreakpoint(), want)
		}
	}
}

// `house` is the obsolete name of the old default. It must resolve to exactly what
// `conservative` runs: same pipeline, same component blocks. Changing the default preset's
// name must not change what runs (#1345).
func TestHouseIsAnAliasOfConservative(t *testing.T) {
	h, err := LoadBytes([]byte("preset: house\n"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := LoadBytes([]byte("preset: conservative\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(h.Pipeline, c.Pipeline) {
		t.Errorf("pipeline: house %v, conservative %v", h.Pipeline, c.Pipeline)
	}
	if !reflect.DeepEqual(h.Components, c.Components) {
		t.Errorf("components differ: house %v, conservative %v", h.Components, c.Components)
	}
	hp, _ := PresetPipeline("house")
	cp, _ := PresetPipeline("conservative")
	if !reflect.DeepEqual(hp, cp) {
		t.Errorf("PresetPipeline: house %v, conservative %v", hp, cp)
	}
	// The pipeline that the old default ran, written out, so a retune of both names fails here.
	want := []string{"format", "dedup", "toon", "cmdfilter", "searchfold", "textclean", "extract", "toolfilter"}
	if !reflect.DeepEqual(c.Pipeline, want) {
		t.Errorf("conservative pipeline = %v, want the old house pipeline %v", c.Pipeline, want)
	}
	if n := c.Components["extract"]; n.Kind == 0 {
		t.Errorf("conservative has no extract block")
	}
}

// A retired preset (it named a heuristic offloader) and a removed component (coref) must not stop
// the proxy: the config loads, a warning is logged, and nothing that was named runs.
func TestRetiredPresetsAndRemovedComponentsLoadWithoutThem(t *testing.T) {
	for name := range retiredPresets {
		if _, ok := presets[name]; ok {
			t.Errorf("preset %q is retired but still in the presets map", name)
		}
		if _, ok := presetConfigs[name]; ok {
			t.Errorf("preset %q is retired but still has a presetConfigs block", name)
		}
		c, err := LoadBytes([]byte("preset: " + name + "\n"))
		if err != nil {
			t.Fatalf("preset %s: %v", name, err)
		}
		if len(c.Pipeline) != 0 {
			t.Errorf("preset %s: pipeline = %v, want empty", name, c.Pipeline)
		}
		if p, ok := PresetPipeline(name); !ok || len(p) != 0 {
			t.Errorf("PresetPipeline(%s) = %v, %v; want empty, true", name, p, ok)
		}
		if _, err := c.Build(nil); err != nil {
			t.Errorf("preset %s: build: %v", name, err)
		}
	}
	// An explicit pipeline in the same document still runs as written.
	c, err := LoadBytes([]byte("preset: codesmart\npipeline: [format, extract]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Pipeline, ","); got != "format,extract" {
		t.Errorf("pipeline = %s, want format,extract", got)
	}
	// coref was removed: the name and its block are dropped, the rest builds.
	c, err = LoadBytes([]byte("pipeline: [format, coref, extract]\ncomponents:\n  coref: {min_tokens: 300}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.Pipeline, ","); got != "format,extract" {
		t.Errorf("pipeline = %s, want format,extract", got)
	}
	if _, ok := c.Components["coref"]; ok {
		t.Error("the removed component's config block was kept")
	}
	if _, err := c.Build(nil); err != nil {
		t.Fatalf("build: %v", err)
	}
}

// TestCGSkillsKey: `cg_skills` takes auto, keep or remove, and a typo is refused when the document is
// written (Validate), not at the next request.
func TestCGSkillsKey(t *testing.T) {
	for _, v := range []string{"", "auto", "keep", "remove"} {
		doc := "preset: conservative\ncg_skills: " + v + "\n"
		if err := Validate([]byte(doc)); err != nil {
			t.Errorf("cg_skills %q refused: %v", v, err)
		}
	}
	for _, v := range []string{"always", "off", "Keep", "true"} {
		if err := Validate([]byte("preset: conservative\ncg_skills: " + v + "\n")); err == nil {
			t.Errorf("cg_skills %q accepted", v)
		}
	}
}

// TestCGSkillsByPreset: the preset sets deferral, and deferral decides the default.
func TestCGSkillsByPreset(t *testing.T) {
	for _, tc := range []struct {
		preset, key string
		keep        bool
	}{
		{"off", "", false}, {"conservative", "", false}, {"medium", "", false}, {"high", "", false},
		{"xhigh", "", false}, {"ultrahigh", "", true},
		{"ultrahigh", "cg_skills: remove\n", false}, {"off", "cg_skills: keep\n", true},
	} {
		c, err := LoadBytes([]byte("preset: " + tc.preset + "\n" + tc.key))
		if err != nil {
			t.Fatal(err)
		}
		p, err := c.Build(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.KeepCGSkills(); got != tc.keep {
			t.Errorf("preset %s %q: KeepCGSkills = %v, want %v", tc.preset, tc.key, got, tc.keep)
		}
	}
}

// The gate of the effort features (#1694). The effort offer (`effort_offer.enabled`) and the effort
// guide are off in every preset. The experiment (`effort_experiment.enabled`) turns both on in the
// ultrahigh preset only. A value of `effort_offer.enabled` in the document, true or false, wins for the
// offer step; the guide needs the experiment AND the offer step.
func TestEffortGateTable(t *testing.T) {
	type want struct{ offer, guide bool }
	var cases []struct {
		doc  string
		want want
	}
	add := func(doc string, offer, guide bool) {
		cases = append(cases, struct {
			doc  string
			want want
		}{doc, want{offer, guide}})
	}
	for name := range presets {
		on := name == "ultrahigh"
		p := "preset: " + name + "\n"
		exp := "effort_experiment:\n  enabled: true\n"
		off := "effort_experiment:\n  enabled: false\n"
		// No flag, or the flag off: nothing, in every preset.
		add(p, false, false)
		add(p+off, false, false)
		// The flag on: everything in ultrahigh, nothing elsewhere.
		add(p+exp, on, on)
		// The explicit offer key alone (no experiment): the step only, never the guide.
		add(p+"effort_offer:\n  enabled: true\n", true, false)
		add(p+"effort_offer:\n  enabled: false\n", false, false)
		// The explicit key with the experiment: the key wins for the step. false also turns the guide off.
		add(p+exp+"effort_offer:\n  enabled: true\n", true, on)
		add(p+exp+"effort_offer:\n  enabled: false\n", false, false)
	}
	add("effort_experiment:\n  enabled: true\n", false, false) // no preset
	add("pipeline: [format]\neffort_experiment:\n  enabled: true\n", false, false)
	for _, tc := range cases {
		c, err := LoadBytes([]byte(tc.doc))
		if err != nil {
			t.Fatalf("%q: %v", tc.doc, err)
		}
		pipe, err := c.Build(nil)
		if err != nil {
			t.Fatalf("%q: %v", tc.doc, err)
		}
		if pipe.EffortOffer() != tc.want.offer || pipe.EffortGuide() != tc.want.guide {
			t.Errorf("%q: offer=%v guide=%v, want offer=%v guide=%v", tc.doc, pipe.EffortOffer(), pipe.EffortGuide(), tc.want.offer, tc.want.guide)
		}
	}
}

// A typo in either key is refused when the document is written (Validate), not at the next request.
func TestEffortKeysRefuseTypos(t *testing.T) {
	for _, doc := range []string{
		"effort_offer:\n  enable: true\n",
		"effort_experiment:\n  enable: true\n",
		"effort_experiments:\n  enabled: true\n",
		"effort_experiment:\n  enabled: maybe\n",
	} {
		if err := Validate([]byte(doc)); err == nil {
			t.Errorf("%q was accepted", doc)
		}
	}
	if err := Validate([]byte("preset: ultrahigh\neffort_experiment:\n  enabled: true\n")); err != nil {
		t.Errorf("the experiment document was refused: %v", err)
	}
}

// The ultrahigh preset no longer carries the effort offer by itself: only the experiment turns it on.
func TestUltrahighDoesNotTurnTheOfferOnByItself(t *testing.T) {
	c, err := LoadBytes([]byte("preset: ultrahigh\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.EffortOffer.Enabled != nil || c.EffortExperiment.Enabled {
		t.Errorf("ultrahigh sets effort keys: offer=%v experiment=%v", c.EffortOffer.Enabled, c.EffortExperiment.Enabled)
	}
	if offer, guide := c.EffortFlags(); offer || guide {
		t.Errorf("EffortFlags = %v, %v; want false, false", offer, guide)
	}
}
