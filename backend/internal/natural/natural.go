package natural

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Key is the pre-normalized comparison key for natural video ordering:
// ASCII digit runs compare numerically so episode 2 precedes episode 10.
type Key struct {
	name      string
	createdAt time.Time
	id        string
}

// NewKey builds a reusable natural-order key from file name, title, id, and
// creation time. Sorting many items should build keys once rather than
// re-normalizing strings on every comparison.
func NewKey(fileName, title, id string, createdAt time.Time) Key {
	return Key{
		name:      firstNonEmptyTrimmed(fileName, title, id),
		createdAt: createdAt,
		id:        id,
	}
}

// Compare returns -1, 0, or 1 comparing k against other in natural order,
// breaking ties by creation time and then id.
func (k Key) Compare(other Key) int {
	if compared := compareTrimmed(k.name, other.name); compared != 0 {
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
	if compared := compareTrimmed(
		firstNonEmptyTrimmed(leftFileName, leftTitle, leftID),
		firstNonEmptyTrimmed(rightFileName, rightTitle, rightID),
	); compared != 0 {
		return compared < 0
	}
	if compared := leftCreatedAt.Compare(rightCreatedAt); compared != 0 {
		return compared < 0
	}
	return leftID < rightID
}

// Compare compares ASCII digit runs numerically while keeping all other
// Unicode runes in a deterministic case-insensitive order (episode 2 < 10).
func Compare(left, right string) int {
	return compareTrimmed(trimSpaceFast(left), trimSpaceFast(right))
}

func compareTrimmed(left, right string) int {
	li, ri := 0, 0
	ln, rn := len(left), len(right)
	for li < ln && ri < rn {
		lb, rb := left[li], right[ri]
		if (lb | rb) < utf8.RuneSelf {
			if lb == rb && uint8(lb-'0') > 9 {
				li++
				ri++
				continue
			}
			if uint8(lb-'0') <= 9 && uint8(rb-'0') <= 9 {
				leftEnd, rightEnd := li+1, ri+1
				for leftEnd < ln && uint8(left[leftEnd]-'0') <= 9 {
					leftEnd++
				}
				for rightEnd < rn && uint8(right[rightEnd]-'0') <= 9 {
					rightEnd++
				}
				leftSig, rightSig := li, ri
				for leftSig < leftEnd-1 && left[leftSig] == '0' {
					leftSig++
				}
				for rightSig < rightEnd-1 && right[rightSig] == '0' {
					rightSig++
				}
				leftSigLen := leftEnd - leftSig
				rightSigLen := rightEnd - rightSig
				if leftSigLen != rightSigLen {
					if leftSigLen < rightSigLen {
						return -1
					}
					return 1
				}
				for k := 0; k < leftSigLen; k++ {
					ld, rd := left[leftSig+k], right[rightSig+k]
					if ld != rd {
						if ld < rd {
							return -1
						}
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
			if uint8(lb-'A') <= 25 {
				lb += 'a' - 'A'
			}
			if uint8(rb-'A') <= 25 {
				rb += 'a' - 'A'
			}
			if lb != rb {
				if lb < rb {
					return -1
				}
				return 1
			}
			li++
			ri++
			continue
		}

		var lr, rr rune
		var lw, rw int
		if lb < utf8.RuneSelf {
			if uint8(lb-'A') <= 25 {
				lb += 'a' - 'A'
			}
			lr, lw = rune(lb), 1
		} else {
			lr, lw = utf8.DecodeRuneInString(left[li:])
			lr = unicode.ToLower(lr)
		}
		if rb < utf8.RuneSelf {
			if uint8(rb-'A') <= 25 {
				rb += 'a' - 'A'
			}
			rr, rw = rune(rb), 1
		} else {
			rr, rw = utf8.DecodeRuneInString(right[ri:])
			rr = unicode.ToLower(rr)
		}
		if lr != rr {
			if lr < rr {
				return -1
			}
			return 1
		}
		li += lw
		ri += rw
	}
	if li < ln {
		return 1
	}
	if ri < rn {
		return -1
	}
	return 0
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

func isASCIIDigitByte(value byte) bool {
	return uint8(value-'0') <= 9
}

func isASCIIDigit(value rune) bool {
	return value >= '0' && value <= '9'
}

func trimSpaceFast(s string) string {
	n := len(s)
	if n == 0 {
		return ""
	}
	if s[0] > ' ' && s[0] < utf8.RuneSelf && s[n-1] > ' ' && s[n-1] < utf8.RuneSelf {
		return s
	}
	return strings.TrimSpace(s)
}

func firstNonEmptyTrimmed(a, b, c string) string {
	if s := trimSpaceFast(a); s != "" {
		return s
	}
	if s := trimSpaceFast(b); s != "" {
		return s
	}
	return trimSpaceFast(c)
}
