package dedupe

import (
	"context"
	"math/rand"
	"testing"
	"time"

	"github.com/nianzhibai/91/backend/internal/mediasig"
)

func windowSignature(seeds ...int64) *mediasig.Signature {
	sig := &mediasig.Signature{Duration: 600 * time.Second}
	for window, seed := range seeds {
		rng := rand.New(rand.NewSource(seed))
		start := time.Duration(90+window*120) * time.Second
		for i := range 6 {
			sig.Frames = append(sig.Frames, mediasig.Frame{
				At: start + time.Duration(i)*mediasig.SampleInterval, Window: window,
				Hash: rng.Uint64(), Informative: true,
			})
		}
	}
	return sig
}

func signedCandidate(id string, size int64, sig *mediasig.Signature) Candidate {
	return Candidate{
		ID: id, Size: size, DurationSeconds: 600, Revision: id,
		CreatedAt: time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC), Signature: sig,
	}
}

func TestBuildExactChannel(t *testing.T) {
	now := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)

	t.Run("prefers_assets_then_age", func(t *testing.T) {
		plan, err := Build(context.Background(), []Candidate{
			{ID: "old", Size: 100, SampledSHA256: "s2:same", AssetScore: 1, CreatedAt: now},
			{ID: "new-complete", Size: 100, SampledSHA256: "s2:same", AssetScore: 2, CreatedAt: now.Add(time.Hour)},
			{ID: "newer-complete", Size: 100, SampledSHA256: "s2:same", AssetScore: 2, CreatedAt: now.Add(2 * time.Hour)},
		}, Options{Channels: ChannelExact})
		if err != nil || len(plan.Actions) != 2 {
			t.Fatalf("actions=%#v err=%v", plan.Actions, err)
		}
		for _, a := range plan.Actions {
			if a.CanonicalVideoID != "new-complete" {
				t.Fatalf("action = %#v, want new-complete", a)
			}
		}
	})

	t.Run("joins_provider_hash_and_sampled_fingerprint", func(t *testing.T) {
		plan, err := Build(context.Background(), []Candidate{
			{ID: "a", ContentHash: "ABC", Size: 100, CreatedAt: now},
			{ID: "b", ContentHash: "abc", Size: 100, SampledSHA256: "s2:s", CreatedAt: now.Add(time.Second)},
			{ID: "c", Size: 100, SampledSHA256: "s2:S", CreatedAt: now.Add(2 * time.Second)},
			{ID: "other-size", Size: 101, SampledSHA256: "s2:s", CreatedAt: now.Add(3 * time.Second)},
		}, Options{Channels: ChannelExact})
		if err != nil || len(plan.Actions) != 2 || plan.Stats.Exact.Groups != 1 {
			t.Fatalf("actions=%#v stats=%#v err=%v", plan.Actions, plan.Stats.Exact, err)
		}
		reasons := map[string]string{}
		for _, a := range plan.Actions {
			if a.CanonicalVideoID != "a" {
				t.Fatalf("action = %#v, want earliest a", a)
			}
			reasons[a.VideoID] = a.Evidence.Reason + ":" + a.Evidence.MatchedVideoID
		}
		if reasons["b"] != ReasonContentHash+":a" || reasons["c"] != ReasonSampledSHA256+":b" {
			t.Fatalf("evidence = %#v", reasons)
		}
	})

	t.Run("ignores_legacy_fingerprint_scheme", func(t *testing.T) {
		keys := ExactKeys(Candidate{ID: "legacy", Size: 100, ContentHash: "hash", SampledSHA256: "abc"})
		if len(keys) != 1 || keys[0].Reason != ReasonContentHash {
			t.Fatalf("keys = %+v, want only provider hash", keys)
		}
		plan, err := Build(context.Background(), []Candidate{
			{ID: "complete", Size: 100, SampledSHA256: "abc"},
			{ID: "truncated", Size: 100, SampledSHA256: "abc"},
		}, Options{Channels: ChannelExact})
		if err != nil || len(plan.Actions) != 0 {
			t.Fatalf("actions=%+v err=%v, want unmerged", plan.Actions, err)
		}
	})
}

func TestBuildCompressesExactAndSignatureToFinalSurvivor(t *testing.T) {
	now := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	shared := windowSignature(1, 2, 3, 4)
	plan, err := Build(context.Background(), []Candidate{
		{ID: "exact-loser", Size: 100, SampledSHA256: "s2:same", AssetScore: 0, CreatedAt: now, DurationSeconds: 300, Signature: shared, Revision: "1"},
		{ID: "exact-winner", Size: 100, SampledSHA256: "s2:same", AssetScore: 1, CreatedAt: now.Add(time.Second), DurationSeconds: 300, Signature: shared, Revision: "2"},
		{ID: "content-winner", Size: 200, SampledSHA256: "s2:different", AssetScore: 0, CreatedAt: now.Add(2 * time.Second), DurationSeconds: 300, Signature: shared, Revision: "3"},
	}, Options{Channels: AllChannels})
	if err != nil || len(plan.Actions) != 2 {
		t.Fatalf("actions=%#v err=%v", plan.Actions, err)
	}
	for _, a := range plan.Actions {
		if a.CanonicalVideoID != "content-winner" {
			t.Fatalf("action = %#v, want final canonical content-winner", a)
		}
		if a.VideoID == "exact-loser" {
			if a.Evidence.Reason != ReasonSampledSHA256 || a.Evidence.MatchedVideoID != "exact-winner" || a.Evidence.SelectedVideoID != "exact-winner" || a.Evidence.SelectionReason != "more_complete_assets" {
				t.Fatalf("exact evidence mutated: %+v", a.Evidence)
			}
		} else if a.Evidence.Reason != ReasonSignature || a.Evidence.MatchedVideoID != "content-winner" || a.Evidence.SelectionReason != "larger_file" {
			t.Fatalf("content evidence = %+v", a.Evidence)
		}
	}
	if plan.Redirects["exact-loser"] != "content-winner" || plan.Redirects["exact-winner"] != "content-winner" ||
		plan.Stats.Exact.Deleted != 1 || plan.Stats.Signature.Deleted != 1 {
		t.Fatalf("redirects=%#v stats=%#v", plan.Redirects, plan.Stats)
	}
}

func TestBuildSignatureChannel(t *testing.T) {
	t.Run("direct_strong_matches_only_and_survivor_reviews", func(t *testing.T) {
		plan, err := Build(context.Background(), []Candidate{
			signedCandidate("a", 100, windowSignature(1, 2, 3, 4)),
			signedCandidate("b", 200, windowSignature(1, 2, 3, 5)),
			signedCandidate("c", 300, windowSignature(6, 2, 3, 5)),
		}, Options{Channels: ChannelSignature})
		if err != nil || len(plan.Actions) != 1 || plan.Actions[0].VideoID != "b" || plan.Actions[0].CanonicalVideoID != "c" {
			t.Fatalf("actions=%#v err=%v", plan.Actions, err)
		}
		ev := plan.Actions[0].Evidence
		if ev.Reason != ReasonSignature || ev.MatchedVideoID != "c" || ev.Match == nil || ev.Match.Signature.Verdict != mediasig.VerdictStrong {
			t.Fatalf("evidence = %+v", ev)
		}
		if len(plan.Reviews) != 1 {
			t.Fatalf("reviews = %+v", plan.Reviews)
		}
		r := plan.Reviews[0]
		if r.LeftID != "a" || r.RightID != "c" || r.Match.LeftID != "a" || r.Match.RightID != "b" || r.Match.Signature.Verdict != mediasig.VerdictStrong {
			t.Fatalf("review = %+v", r)
		}
	})

	t.Run("merges_star_into_largest_and_skips_distinct_pairs", func(t *testing.T) {
		star, err := Build(context.Background(), []Candidate{
			signedCandidate("small", 100, windowSignature(1, 2, 3, 4)),
			signedCandidate("large", 300, windowSignature(1, 2, 3, 4)),
			signedCandidate("medium", 200, windowSignature(1, 2, 3, 4)),
			signedCandidate("other", 400, windowSignature(7, 8, 9, 10)),
		}, Options{Channels: ChannelSignature})
		if err != nil || len(star.Actions) != 2 || len(star.Reviews) != 0 {
			t.Fatalf("star actions=%#v reviews=%#v err=%v", star.Actions, star.Reviews, err)
		}
		for _, a := range star.Actions {
			if a.CanonicalVideoID != "large" || a.Evidence.SelectionReason != "larger_file" {
				t.Fatalf("action = %#v", a)
			}
		}

		distinct := func(l, r string) bool { return (l == "a" && r == "b") || (l == "b" && r == "a") }
		plan, err := Build(context.Background(), []Candidate{
			signedCandidate("a", 100, windowSignature(1, 2, 3, 4)),
			signedCandidate("b", 200, windowSignature(1, 2, 3, 4)),
			signedCandidate("c", 300, windowSignature(1, 2, 7, 8)),
		}, Options{Channels: ChannelSignature, Distinct: distinct})
		if err != nil || len(plan.Actions) != 0 || len(plan.Reviews) != 2 || plan.Stats.Signature.Comparisons != 2 {
			t.Fatalf("distinct actions=%#v reviews=%+v stats=%+v err=%v", plan.Actions, plan.Reviews, plan.Stats.Signature, err)
		}
		for _, r := range plan.Reviews {
			if r.LeftID == "a" && r.RightID == "b" {
				t.Fatalf("distinct pair reviewed: %+v", r)
			}
		}
	})
}

func TestSignatureEligibilityAndDurationTolerance(t *testing.T) {
	minimum := int(mediasig.MinDuration / time.Second)
	if !SignatureEligible(Candidate{DurationSeconds: minimum}) || SignatureEligible(Candidate{DurationSeconds: minimum - 1}) {
		t.Fatalf("eligibility must start at %ds", minimum)
	}
	left := signedCandidate("a", 100, windowSignature(1, 2, 3, 4))
	right := signedCandidate("b", 100, windowSignature(1, 2, 3, 4))
	right.DurationSeconds = left.DurationSeconds + DurationToleranceSeconds
	if _, verdict := MatchSignature(left, right); verdict != mediasig.VerdictStrong {
		t.Fatalf("within tolerance: verdict = %v", verdict)
	}
	right.DurationSeconds++
	if _, verdict := MatchSignature(left, right); verdict != mediasig.VerdictNone {
		t.Fatalf("beyond tolerance: verdict = %v", verdict)
	}
}
