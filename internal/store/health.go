package store

import (
	"fmt"
	"os"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/alfirus/vectorizer/internal/embedding"
)

// keyParam hunts query-string / form-style secrets (Google's ?key=, tokens,
// signatures) so a transport error that embeds the request URL can never
// carry a live credential into the probe store — and from there into the
// unauthenticated /health output (V3).
var keyParam = regexp.MustCompile(`(?i)([?&](?:key|api[_-]?key|token|signature|sig|auth)[=:])([^&\s"';]+)`)

// ScrubError redacts credential-bearing query parameters from an error
// string before it is stored or served. Applied at the single choke point
// (probeOnce) AND again where /health renders, so a missed caller cannot
// reintroduce the leak.
func ScrubError(s string) string {
	if s == "" {
		return ""
	}
	return keyParam.ReplaceAllString(s, "${1}REDACTED")
}

// EmbeddingProbe is the last observed state of the embedding provider.
//
// Why this exists: /health used to report "ok" from CONFIG ONLY (provider name
// + model string), so a dead LM Studio was invisible — and health.go's callers
// hardcoded "healthy" on top of that. A 30-minute embedder outage during a
// 2h4m index run went completely unreported.
type EmbeddingProbe struct {
	Status    string    // "ok" | "degraded" | "unknown"
	LastOK    time.Time // zero if never succeeded
	LastErr   string    // most recent failure, empty when ok
	CheckedAt time.Time // when the last probe finished
}

// probeTimeout bounds ONE embed call inside the background probe. Deliberately
// shorter than EMBED_TIMEOUT_SECS (30s user path): this runs off the request
// path, so a long timeout only delays status updates. Raised 8s -> 20s
// (t_bd135e8c, 2026-12-07): measured end-to-end store p50 ~4.8s / p95 ~14.4s
// on ns539881 under load, so 8s flapped "degraded" on the tail while user
// traffic (30s budget) was fine. 20s clears the p95 with headroom yet stays
// under probeInterval (30s) so consecutive probes cannot pile up.
const probeTimeout = 20 * time.Second

// probeInterval is how often the background probe refreshes. Matches the
// Docker healthcheck interval (30s) so the two stay roughly in step.
const probeInterval = 30 * time.Second

// embedProbe holds the latest probe result. Package-level (like GlobalMetrics
// and GlobalUsage) so /health can read it without a Store field — keeps Store
// copyable and keeps the read lock-free, because /health MUST NOT block.
var embedProbe atomic.Pointer[EmbeddingProbe]

// EmbeddingHealth returns the cached probe result and never touches the
// network. Callers on the request path (health endpoints) rely on that: a
// synchronous probe would hang /health for up to EMBED_TIMEOUT_SECS and the
// Docker healthcheck (5s timeout, 3 retries) would restart the container.
func EmbeddingHealth() EmbeddingProbe {
	if p := embedProbe.Load(); p != nil {
		return *p
	}
	return EmbeddingProbe{Status: "unknown"}
}

// EmbeddingModelName is the configured model, independent of whether the
// provider answers — so a degraded report still names what is down.
func EmbeddingModelName() string {
	if m := os.Getenv("EMBED_MODEL"); m != "" {
		return m
	}
	return "text-embedding-nomic-embed-text-v2"
}

// StartEmbeddingProbe probes the embedder every probeInterval in the goroutine
// it spawns, seeding one result immediately. Returns a stop function.
//
// On recovery (a probe result that flips the cached status to ok) the
// deferred-update drain hook fires once per transition, so entries queued
// while degraded (t_7c865ae4 inbox) replay automatically without callers
// having to poll. The hook runs in its own goroutine — a slow drain never
// stalls the probe ticker.
//
// The probe runs in its own goroutine per tick so a hung embedder cannot
// stall the ticker loop; the per-probe timeout reaps it.
//
// NOTE: the probe closes over the SAME embedder object the handlers share
// (main.go passes one embedService to both the store and StartEmbeddingProbe,
// and /admin/embedding mutates that object in place via Set* — no
// replacement). Verified against the wrappers (Dedup/Gate forward Set* to
// inner; Service.SetBaseURL assigns the field).
func StartEmbeddingProbe(embed embedding.Embedder) (stop func()) {
	if embed == nil {
		return func() {}
	}
	done := make(chan struct{})
	var once atomic.Bool

	var prev atomic.Bool // true once we have served at least one ok
	run := func() {
		res := probeOnce(embed, probeTimeout)
		was := prev.Load()
		embedProbe.Store(&res)
		if res.Status != "ok" {
			prev.Store(false)
			return
		}
		prev.Store(true)
		if !was {
			// First ok, or recovery after non-ok: drain the inbox.
			go fireReplayHook()
		}
	}
	go func() {
		run() // seed immediately — never serve "unknown" for a full interval
		t := time.NewTicker(probeInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				// Guard against pile-up if an embed call outlives its timeout.
				if once.CompareAndSwap(false, true) {
					go func() {
						run()
						once.Store(false)
					}()
				}
			case <-done:
				return
			}
		}
	}()
	var closed atomic.Bool
	return func() {
		if closed.CompareAndSwap(false, true) {
			close(done)
		}
	}
}

// probeOnce performs exactly one bounded embed call and reports the outcome.
// Pure with respect to package state — unit-testable.
//
// The probe deliberately bypasses the shared Gate semaphore (via Unwrap):
// a wedged probe must never hold one of the 4 global embed slots and
// throttle real traffic (F14).
func probeOnce(embed embedding.Embedder, timeout time.Duration) EmbeddingProbe {
	if embed == nil {
		return EmbeddingProbe{Status: "unknown", CheckedAt: time.Now()}
	}
	if g, ok := embed.(interface{ Unwrap() embedding.Embedder }); ok {
		embed = g.Unwrap()
	}
	type outcome struct {
		err error
	}
	ch := make(chan outcome, 1) // buffered: the worker never blocks on send
	go func() {
		_, err := embed.EmbedSingle("health probe")
		ch <- outcome{err: err}
	}()

	now := time.Now()
	select {
	case o := <-ch:
		if o.err != nil {
			// V3: the error may embed the request URL (Go's url.Error
			// carries the full URL) — scrub before storing, since the
			// stored text is served on the unauthenticated /health route.
			return EmbeddingProbe{Status: "degraded", LastErr: ScrubError(o.err.Error()), CheckedAt: now}
		}
		return EmbeddingProbe{Status: "ok", LastOK: now, CheckedAt: now}
	case <-time.After(timeout):
		return EmbeddingProbe{
			Status:    "degraded",
			LastErr:   fmt.Sprintf("embed call exceeded %s", timeout),
			CheckedAt: now,
		}
	}
}
