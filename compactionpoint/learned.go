package compactionpoint

import (
	"encoding/json"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rossoctl/context-guru/agent"
	"github.com/rossoctl/context-guru/internal/modelinfo"
	"github.com/rossoctl/context-guru/store"
)

// THE LEARNED COMPACTION POINT (#1629).
//
// No request field tells where a client compacts, so the proxy watches. When the client sends its own
// compaction request, the billed input of the request just before it (the same thread, else the same
// session) is one observation of C. Observations are kept by (client, model, route) in the tenant's store, so
// a hosted proxy keeps them for each tenant and never shares them. A record holds numbers only.
//
// RULES
//
//   - A value needs MinLearned (3) observations that agree. The value is their median.
//   - A record expires when the client version changes (the client's rule may have changed), else each
//     observation expires after LearnedTTL (7 days).
//   - An observation under MinObserved (100,000) is dropped. A person who types /compact early is not the
//     client's own threshold, and no 200k-window client acts below that.
//   - Two clusters (for example about 367k and about 967k, the Claude Code 2.1.334 default and a 1M setting):
//     the observations are sorted and split at the biggest jump, when the jump is a factor of 1.5 or more.
//     The key already holds the route (the provider and the wire), so one key means one route. Two clusters in
//     one key mean two settings behind one route. The value comes from the cluster of the NEWEST observation,
//     because that is how the client acts now. That cluster needs MinLearned observations too.
//   - A learned value at or above an exact window is dropped where the accountant takes it, as any C is.
//   - It never beats a setting. If the learned value is more than 10% off the setting, the proxy counts it
//     (LearnedDisagreements) and logs it. The setting is still used.
//
// FALLBACK. A store that keeps nothing, an unreadable record, a client with no version or any panic gives
// "not learned": the next step of the chain (the operator's value, then the table) answers.

const (
	// MinLearned is the number of observations a learned value needs.
	MinLearned = 3
	// LearnedTTL is how long one observation counts.
	LearnedTTL = 7 * 24 * time.Hour
	// MinObserved is the smallest billed input that counts as an observation.
	MinObserved = 100_000
	// maxObserved bounds a record: the oldest observation goes first.
	maxObserved = 15
	// clusterRatio is the jump between neighbours that splits two clusters.
	clusterRatio = 1.5
	// disagreeRatio is how far a learned value may be from a setting before it counts as a disagreement.
	disagreeRatio = 0.10
)

// LearnKey names one learned record. Route is the host's short name for the way the request goes to the
// provider (for example the provider and the wire). The model is normalized here.
type LearnKey struct {
	Client  Client
	Model   string
	Route   string
	Version string // the client's version; empty means the record is neither read nor written
}

// LearnKeyFor is the key of a request: its client (agent.Identify), model and route. Only Claude Code is
// learned today (the approved scope). Any other client gives a key that is not ok, so nothing is read or
// written for it.
func LearnKeyFor(cl agent.Client, model, route string) LearnKey {
	if ClientOf(cl) != ClientClaude {
		return LearnKey{}
	}
	return LearnKey{Client: ClientClaude, Model: model, Route: route, Version: cl.Version}
}

// RouteOf is the route part of a LearnKey: the provider and the wire of the request.
func RouteOf(provider, wire string) string { return provider + ":" + wire }

func (k LearnKey) storeKey() string {
	return store.LearnedPrefix + string(k.Client) + "|" + modelinfo.NormalizeID(k.Model) + "|" + k.Route
}

func (k LearnKey) ok() bool { return k.Client != ClientNone && k.Model != "" && k.Version != "" }

type observed struct {
	At int64 `json:"t"` // unix seconds
	N  int   `json:"n"` // billed input tokens
}

type learnedRec struct {
	Version string     `json:"v"`
	Obs     []observed `json:"o"`
}

// KV is the part of store.Store the learner uses.
type KV interface {
	Put(key string, payload []byte)
	Get(key string) ([]byte, bool)
}

// Learner reads and writes the learned records. The zero value uses the real clock. It is safe for
// concurrent use: writes of one process take one lock.
type Learner struct {
	// Now is the clock. Nil means time.Now. Tests inject one.
	Now func() time.Time
}

var learnMu sync.Mutex

var learnedDisagreements atomic.Int64

// loggedDisagree holds the disagreements already logged. It grows with each distinct (key, learned value,
// setting) triple, not only with the keys. A learned value or a setting that changes adds one entry.
var loggedDisagree sync.Map

// LearnedDisagreements is the number of times a learned value differed from the user's setting by more
// than 10% (the setting won). It is for /stats and the metrics.
func LearnedDisagreements() int64 { return learnedDisagreements.Load() }

func (l Learner) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func load(st KV, key string) learnedRec {
	b, ok := st.Get(key)
	if !ok || len(b) == 0 {
		return learnedRec{}
	}
	var r learnedRec
	if json.Unmarshal(b, &r) != nil {
		return learnedRec{}
	}
	return r
}

// Observe records that the client compacted after a request that billed `billed` input tokens. It never
// fails the request: a bad key, a small count or a panic records nothing.
func (l Learner) Observe(st KV, k LearnKey, billed int) {
	if st == nil || !k.ok() || billed < MinObserved {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Debug("context-guru: compactionpoint: an observation was not stored", "panic", r)
		}
	}()
	now := l.now()
	key := k.storeKey()
	learnMu.Lock()
	defer learnMu.Unlock()
	rec := load(st, key)
	if rec.Version != k.Version {
		rec = learnedRec{Version: k.Version}
	}
	rec.Obs = append(fresh(rec.Obs, now), observed{At: now.Unix(), N: billed})
	if len(rec.Obs) > maxObserved {
		rec.Obs = rec.Obs[len(rec.Obs)-maxObserved:]
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	st.Put(key, b)
}

func fresh(obs []observed, now time.Time) []observed {
	out := make([]observed, 0, len(obs)+1)
	for _, o := range obs {
		if age := now.Sub(time.Unix(o.At, 0)); age >= 0 && age < LearnedTTL && o.N >= MinObserved {
			out = append(out, o)
		}
	}
	return out
}

// value is the learned C for k, in billed tokens, or 0.
func (l Learner) value(st KV, k LearnKey) int {
	if st == nil || !k.ok() {
		return 0
	}
	defer func() { _ = recover() }()
	learnMu.Lock()
	rec := load(st, k.storeKey())
	learnMu.Unlock()
	if rec.Version != k.Version {
		return 0
	}
	obs := fresh(rec.Obs, l.now())
	if len(obs) < MinLearned {
		return 0
	}
	return clusterMedian(obs)
}

// Point is the learned C for k, as an absolute point, or ok false. window (0 = unknown) only fills Frac. A
// learned C at or above an exact window is dropped later, where the accountant takes it (Limits.ForAccountant).
func (l Learner) Point(st KV, k LearnKey, window int) (Point, bool) {
	v := l.value(st, k)
	if v <= 0 {
		return Point{}, false
	}
	p := Point{Abs: v, Source: Learned,
		Note: "the median billed input of the last request before the client's own compaction, seen " +
			"3 times or more for this client, model and route, since the last client version change"}
	if window > 0 {
		p.Frac = min(float64(v)/float64(window), 1)
	}
	return p, true
}

// NoteDisagreement counts and logs a learned value that is more than 10% off the setting that won.
// It changes nothing else.
func (l Learner) NoteDisagreement(st KV, k LearnKey, setting Point) {
	if setting.Abs <= 0 {
		return
	}
	v := l.value(st, k)
	if v <= 0 {
		return
	}
	d := float64(v-setting.Abs) / float64(setting.Abs)
	if d < 0 {
		d = -d
	}
	if d <= disagreeRatio {
		return
	}
	learnedDisagreements.Add(1)
	// Log once for each (key, learned value, setting): the counter counts every request.
	logKey := k.storeKey() + "|" + strconv.Itoa(v) + "|" + strconv.Itoa(setting.Abs)
	if _, seen := loggedDisagree.LoadOrStore(logKey, struct{}{}); seen {
		return
	}
	slog.Info("context-guru: the client compacts at another point than its setting says; the setting is used",
		"client", string(k.Client), "model", k.Model, "setting_tokens", setting.Abs, "learned_tokens", v)
}

// clusterMedian is the median of the cluster of the newest observation. See the rules above.
func clusterMedian(obs []observed) int {
	newest := obs[0]
	for _, o := range obs {
		if o.At >= newest.At {
			newest = o
		}
	}
	vals := make([]int, len(obs))
	for i, o := range obs {
		vals[i] = o.N
	}
	sort.Ints(vals)
	// Split at the biggest jump, when it is a factor of clusterRatio or more.
	cut, best := 0, 1.0
	for i := 1; i < len(vals); i++ {
		if r := float64(vals[i]) / float64(vals[i-1]); r > best {
			best, cut = r, i
		}
	}
	if best >= clusterRatio {
		if newest.N >= vals[cut] {
			vals = vals[cut:]
		} else {
			vals = vals[:cut]
		}
	}
	if len(vals) < MinLearned {
		return 0
	}
	m := len(vals) / 2
	if len(vals)%2 == 1 {
		return vals[m]
	}
	return (vals[m-1] + vals[m]) / 2
}
