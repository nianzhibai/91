package catalog

import (
	"time"

	"github.com/nianzhibai/91/backend/internal/natural"
)

// NaturalVideoOrderLess is the natural order of videos inside one directory:
// file names compare digit runs numerically, so episode 2 precedes episode 10.
func NaturalVideoOrderLess(left, right *Video) bool {
	if left == nil || right == nil {
		return left != nil
	}
	return NaturalVideoOrderFieldsLess(
		left.FileName,
		left.Title,
		left.ID,
		left.CreatedAt,
		right.FileName,
		right.Title,
		right.ID,
		right.CreatedAt,
	)
}

// NaturalVideoOrderFieldsLess is NaturalVideoOrderLess over the fields it
// reads, for callers that load only those columns.
func NaturalVideoOrderFieldsLess(
	leftFileName, leftTitle, leftID string,
	leftCreatedAt time.Time,
	rightFileName, rightTitle, rightID string,
	rightCreatedAt time.Time,
) bool {
	return natural.FieldsLess(
		leftFileName, leftTitle, leftID, leftCreatedAt,
		rightFileName, rightTitle, rightID, rightCreatedAt,
	)
}

type naturalVideoKey = natural.Key

func newNaturalVideoKey(fileName, title, id string, createdAt time.Time) naturalVideoKey {
	return natural.NewKey(fileName, title, id, createdAt)
}

func naturalCompare(left, right string) int {
	return natural.Compare(left, right)
}

func naturalRunes(value string) []rune {
	return natural.Runes(value)
}

func compareNaturalRunes(left, right []rune) int {
	return natural.CompareRunes(left, right)
}
