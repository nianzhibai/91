package natural

import (
	"strings"
	"time"
)

// Key is the pre-normalized comparison key for natural video ordering:
// ASCII digit runs compare numerically so episode 2 precedes episode 10.
type Key struct {
	name      []rune
	createdAt time.Time
	id        string
}

// NewKey builds a reusable natural-order key from file name, title, id, and
// creation time. Sorting many items should build keys once rather than
// re-normalizing strings on every comparison.
func NewKey(fileName, title, id string, createdAt time.Time) Key {
	return Key{
		name:      Runes(firstNonEmpty(fileName, title, id)),
		createdAt: createdAt,
		id:        id,
	}
}

// Compare returns -1, 0, or 1 comparing k against other in natural order,
// breaking ties by creation time and then id.
func (k Key) Compare(other Key) int {
	if compared := CompareRunes(k.name, other.name); compared != 0 {
		return compared
	}
	if compared := k.createdAt.Compare(other.createdAt); compared != 0 {
		return compared
	}
	return strings.Compare(k.id, other.id)
}

// FieldsLess compares two videos' natural-order fields directly.
func FieldsLess(
	leftFileName, leftTitle, leftID string,
	leftCreatedAt time.Time,
	rightFileName, rightTitle, rightID string,
	rightCreatedAt time.Time,
) bool {
	left := NewKey(leftFileName, leftTitle, leftID, leftCreatedAt)
	right := NewKey(rightFileName, rightTitle, rightID, rightCreatedAt)
	return left.Compare(right) < 0
}

// Compare compares ASCII digit runs numerically while keeping all other
// Unicode runes in a deterministic case-insensitive order (episode 2 < 10).
func Compare(left, right string) int {
	return CompareRunes(Runes(left), Runes(right))
}

// Runes normalizes a string for repeated natural comparisons.
func Runes(value string) []rune {
	return []rune(strings.ToLower(strings.TrimSpace(value)))
}

// CompareRunes compares two pre-normalized rune slices in natural order.
func CompareRunes(leftRunes, rightRunes []rune) int {
	for li, ri := 0, 0; li < len(leftRunes) && ri < len(rightRunes); {
		if isASCIIDigit(leftRunes[li]) && isASCIIDigit(rightRunes[ri]) {
			leftEnd, rightEnd := li, ri
			for leftEnd < len(leftRunes) && isASCIIDigit(leftRunes[leftEnd]) {
				leftEnd++
			}
			for rightEnd < len(rightRunes) && isASCIIDigit(rightRunes[rightEnd]) {
				rightEnd++
			}
			leftSignificant, rightSignificant := li, ri
			for leftSignificant < leftEnd-1 && leftRunes[leftSignificant] == '0' {
				leftSignificant++
			}
			for rightSignificant < rightEnd-1 && rightRunes[rightSignificant] == '0' {
				rightSignificant++
			}
			leftDigits := leftRunes[leftSignificant:leftEnd]
			rightDigits := rightRunes[rightSignificant:rightEnd]
			if len(leftDigits) != len(rightDigits) {
				if len(leftDigits) < len(rightDigits) {
					return -1
				}
				return 1
			}
			for index := range leftDigits {
				if leftDigits[index] < rightDigits[index] {
					return -1
				}
				if leftDigits[index] > rightDigits[index] {
					return 1
				}
			}
			// Numerically equal runs use the shorter spelling first: 2 before 02.
			if leftEnd-li != rightEnd-ri {
				if leftEnd-li < rightEnd-ri {
					return -1
				}
				return 1
			}
			li, ri = leftEnd, rightEnd
			continue
		}
		if leftRunes[li] < rightRunes[ri] {
			return -1
		}
		if leftRunes[li] > rightRunes[ri] {
			return 1
		}
		li++
		ri++
	}
	if len(leftRunes) < len(rightRunes) {
		return -1
	}
	if len(leftRunes) > len(rightRunes) {
		return 1
	}
	return 0
}

func isASCIIDigit(value rune) bool {
	return value >= '0' && value <= '9'
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
