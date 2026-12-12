package scriptcrawler

import (
	"context"
	"strings"
	"time"

	"github.com/nianzhibai/91/backend/internal/applog"
	"github.com/nianzhibai/91/backend/internal/catalog"
	"github.com/nianzhibai/91/backend/internal/dedupe"
	"github.com/nianzhibai/91/backend/internal/mediaasset"
	"github.com/nianzhibai/91/backend/internal/mediasig"
	"github.com/nianzhibai/91/backend/internal/preview"
)

// nearDuplicateCandidateLimit bounds the library videos compared with one
// download. Thresholds are shared with maintenance through dedupe and mediasig.
const nearDuplicateCandidateLimit = 200

type nearDuplicateMatch struct {
	video *catalog.Video
	match dedupe.Match
}

func (m *nearDuplicateMatch) evidence(matchedID, selectedID, selectionReason string) dedupe.Evidence {
	evidence := dedupe.NewEvidence(m.match.Reason, matchedID, selectedID, selectionReason)
	evidence.Match = &m.match
	return evidence
}

func (c *Importer) recordSkippedDuplicate(ctx context.Context, source, canonical *catalog.Video, sourceID, discoveryKey string, evidence dedupe.Evidence) error {
	return c.cfg.Catalog.RecordCrawlerDuplicate(ctx, source, canonical, catalog.CrawlerSourceSeen{
		Kind: Kind, DriveID: c.cfg.Driver.ID(), SourceID: sourceID, DiscoveryKey: discoveryKey,
		Status: "duplicate", SampledSHA256: source.SampledSHA256, Size: source.Size,
	}, evidence)
}

// findNearDuplicateVideo compares the downloaded file with library videos of
// nearly the same duration by perceptual signature. It catches re-encodes,
// letterboxed and watermarked copies whose bytes, titles and covers differ.
// Like media jobs, it runs whatever the preview switch says.
func (c *Importer) findNearDuplicateVideo(ctx context.Context, source *catalog.Video, sourceVideoPath string) (*nearDuplicateMatch, error) {
	match, _, _, err := c.findNearDuplicateWithSignature(ctx, source, sourceVideoPath, 0)
	return match, err
}

// findNearDuplicateWithSignature behaves like findNearDuplicateVideo and also
// returns the extracted perceptual signature (plus completeness flag) so an
// admitted video can persist it immediately without decoding the same windows
// again during generation.
func (c *Importer) findNearDuplicateWithSignature(ctx context.Context, source *catalog.Video, sourceVideoPath string, exactDuration float64) (*nearDuplicateMatch, *mediasig.Signature, bool, error) {
	if c == nil || c.cfg.Catalog == nil || source == nil {
		return nil, nil, false, nil
	}
	left := dedupe.Candidate{ID: source.ID, DurationSeconds: source.DurationSeconds}
	sourceVideoPath = strings.TrimSpace(sourceVideoPath)
	if sourceVideoPath == "" || !dedupe.SignatureEligible(left) {
		return nil, nil, false, nil
	}
	candidates, err := c.cfg.Catalog.ListSignedNearDuplicateCandidates(ctx, source, dedupe.DurationToleranceSeconds, nearDuplicateCandidateLimit)
	if err != nil || len(candidates) == 0 {
		return nil, nil, false, err
	}
	return c.findSignatureDuplicate(ctx, left, sourceVideoPath, exactDuration, candidates)
}

// findSignatureDuplicate samples the downloaded file at the teaser windows
// and compares it with the stored signatures of the candidates. Only strong
// matches count; probable pairs are imported and left to maintenance review.
func (c *Importer) findSignatureDuplicate(ctx context.Context, left dedupe.Candidate, sourceVideoPath string, exactDuration float64, candidates []catalog.SignedNearDuplicateCandidate) (*nearDuplicateMatch, *mediasig.Signature, bool, error) {
	durationSec := exactDuration
	if !mediaasset.PlausibleMediaDuration(0, durationSec) {
		durationSec = float64(left.DurationSeconds)
	}
	windows := preview.TeaserSourceWindows(durationSec)
	clips := make([]mediasig.Clip, 0, len(windows))
	for _, window := range windows {
		clips = append(clips, mediasig.Clip{Path: sourceVideoPath, Offset: window.Start, Window: window})
	}
	sigDuration := time.Duration(durationSec * float64(time.Second))
	sig, err := mediasig.ExtractWithThreads(ctx, c.cfg.FFmpegPath, c.cfg.FFmpegThreads, sigDuration, clips)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		applog.Warn(ctx, "signature extraction failed", err, "component", applog.ComponentCrawler, "driveId", c.cfg.Driver.ID(), "videoId", left.ID, "stage", "dedupe")
		return nil, nil, false, nil
	}
	left.Signature = sig
	complete := sig != nil && len(windows) > 0 && sig.SampledWindows() == len(windows)
	return matchSignatureAgainstCandidates(left, candidates), sig, complete, nil
}

// matchNearDuplicateSignature compares an already-extracted perceptual
// signature against the current catalog without re-decoding media.
func (c *Importer) matchNearDuplicateSignature(ctx context.Context, source *catalog.Video, sig *mediasig.Signature) (*nearDuplicateMatch, error) {
	if c == nil || c.cfg.Catalog == nil || source == nil || sig == nil {
		return nil, nil
	}
	left := dedupe.Candidate{ID: source.ID, DurationSeconds: source.DurationSeconds, Signature: sig}
	if !dedupe.SignatureEligible(left) {
		return nil, nil
	}
	candidates, err := c.cfg.Catalog.ListSignedNearDuplicateCandidates(ctx, source, dedupe.DurationToleranceSeconds, nearDuplicateCandidateLimit)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	return matchSignatureAgainstCandidates(left, candidates), nil
}

func matchSignatureAgainstCandidates(left dedupe.Candidate, candidates []catalog.SignedNearDuplicateCandidate) *nearDuplicateMatch {
	for _, candidate := range candidates {
		if candidate.Video == nil || candidate.Signature == nil {
			continue
		}
		right := dedupe.Candidate{ID: candidate.Video.ID, DurationSeconds: candidate.Video.DurationSeconds, Signature: candidate.Signature}
		if match, verdict := dedupe.MatchSignature(left, right); verdict == mediasig.VerdictStrong {
			return &nearDuplicateMatch{video: candidate.Video, match: match}
		}
	}
	return nil
}
