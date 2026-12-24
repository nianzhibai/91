package recommend

import "time"

// Candidate is the database-free projection of one visible video used by
// recommendation scoring, directory profiling, and diversity reranking.
type Candidate struct {
	ID             string
	Title          string
	FileName       string
	Author         string
	DriveID        string
	ParentID       string
	DirPath        string
	Tags           []string
	SeriesPrefix   string
	ThumbnailReady bool
	Likes          int
	Dislikes       int
	Views          int
	PublishedAt    time.Time
	CreatedAt      time.Time
}

// TagStats carries corpus-level document frequencies used to compute tag IDF.
// Keys in DocFreq are matched case-insensitively after trimming whitespace.
type TagStats struct {
	TotalVideos int
	DocFreq     map[string]int
	normalized  bool
}

// DirProfile summarizes whether a directory behaves like a thematic folder
// and whether its contents look like an ordered multi-part series.
type DirProfile struct {
	Semantic bool
	TopShare float64
	Series   bool
}

// ScoredCandidate pairs a candidate with its composite score and interpretable
// factor breakdown.
type ScoredCandidate struct {
	Candidate      Candidate
	Score          float64
	Relevance      float64
	TagScore       float64
	AuthorScore    float64
	DirScore       float64
	SeriesScore    float64
	QualityScore   float64
	FreshnessScore float64
	SameParent     bool
	IsExplore      bool
}

// RelatedRequest holds all pure inputs for picking related videos on a video
// detail page.
type RelatedRequest struct {
	Anchor     Candidate
	Candidates []Candidate
	Explore    []Candidate
	TagStats   TagStats
	Now        time.Time
	Limit      int
}
